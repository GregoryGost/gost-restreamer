package youtube

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"math"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/GregoryGost/gost-restreamer/internal/chat/diagnostic"
	"github.com/GregoryGost/gost-restreamer/internal/chat/ingresslog"
	"github.com/GregoryGost/gost-restreamer/internal/core"
	"github.com/GregoryGost/gost-restreamer/internal/monitoring/logging"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/dynamicpb"
)

// Read читает один серверный поток YouTube для req.Key.ChannelID. До первого
// ответа действует срок подключения, затем чтением управляет ctx. Все вызовы
// sink используют req.Token. Журнал получает элементы пакета до публикации.
// При сетевом разрыве или отзыве допуска к пакету
// ChatReadRetry возвращает позицию последнего обработанного пакета, если ctx
// ещё действует. Новая попытка принадлежит Manager. readErr сохраняет локальный
// исход чтения для журнала при закрытии физического RPC.
func (a *Adapter) Read(ctx context.Context, req core.ChatReadRequest, sink core.ChatAdapterSink) (readErr error) {
	if ctx == nil || sink == nil || req.Key.Provider != core.ChatYouTube ||
		!validLiveChatID(req.Key.ChannelID) || !validResumeToken(req.ResumeToken) {
		return core.ErrInvalid
	}
	// err останавливает отменённую попытку до открытия сетевого ресурса.
	if err := ctx.Err(); err != nil {
		return err
	}
	// credentials содержат серверный ключ точного аккаунта читателя.
	credentials := req.Credentials
	if credentials.Provider != core.ChatYouTube || credentials.AccountID != req.Key.AccountID ||
		credentials.Bundle.Validate(core.ChatYouTube) != nil || !validAPIKey(credentials.Bundle.YouTube.APIKey) {
		return sink.Status(ctx, req.Token, core.ChatAuthRequired, core.ChatReasonCredentials)
	}
	// method определяет форму запроса и ответов. err остаётся локальной ошибкой схемы.
	method, err := loadStreamSchema()
	if err != nil {
		return sink.Status(ctx, req.Token, core.ChatFailed, core.ChatReasonConfiguration)
	}
	// connection принадлежит только текущему Read, err сообщает об ошибке настройки клиента.
	connection, err := grpc.NewClient(a.grpcTarget,
		grpc.WithTransportCredentials(a.grpcCredentials), grpc.WithDisableRetry(), grpc.WithDisableServiceConfig(),
		grpc.WithDefaultCallOptions(grpc.MaxCallRecvMsgSize(int(min(a.limits.UpstreamMessageBytes, uint64(math.MaxInt))))),
	)
	if err != nil {
		return sink.Status(ctx, req.Token, core.ChatFailed, core.ChatReasonConfiguration)
	}
	// logCtx связывает записи с читателем, started отсчитывает длительность RPC.
	// Обе переменные устанавливаются только для диагностики на DEBUG.
	var logCtx context.Context
	var started time.Time
	// rpcErr хранит исход gRPC до подстановки локальной причины отмены.
	// failure содержит вычисленную для Manager причину и задержку.
	var rpcErr error
	var failure streamFailure
	// connectTimeout отмечает отмену локальным таймером до первого ответа.
	// endedByResponse отмечает завершение чата по данным платформы, даже без итогового статуса RPC.
	var connectTimeout, endedByResponse bool
	// Отложенная функция освобождает соединение на любом пути возврата и затем
	// записывает исход, полученный при чтении RPC или обработке данных.
	defer func() {
		_ = connection.Close()
		if logCtx != nil {
			a.logStreamFinish(logCtx, time.Since(started), rpcErr, readErr, failure, connectTimeout, endedByResponse)
		}
	}()
	if a.logger != nil && a.logger.Enabled(ctx, slog.LevelDebug) {
		logCtx = diagnostic.With(ctx, slog.String("stream_id", string(req.StreamID)),
			slog.String("session_id", string(req.Key.Session.SessionID)), slog.String("account_id", string(req.Key.AccountID)),
			slog.String("channel_id", req.Key.ChannelID))
		a.logStreamStart(logCtx, req, credentials.Bundle.YouTube.APIKey)
		started = time.Now()
	}

	// rpcCtx обслуживает сетевой поток. cancel закрывает его при выходе,
	// stopConnectTimer завершает ожидание первого сообщения без остановки RPC.
	rpcCtx, cancel, stopConnectTimer := streamContext(ctx, a.limits.ConnectTimeout)
	defer cancel()
	defer stopConnectTimer()
	rpcCtx = metadata.NewOutgoingContext(rpcCtx, metadata.Pairs(apiKeyHeader, credentials.Bundle.YouTube.APIKey))
	// stream получает единственный ответный поток, err может содержать отказ до первого ответа.
	stream, err := startStream(rpcCtx, connection, method, req)
	if err != nil {
		rpcErr = err
		connectTimeout = ctx.Err() == nil && rpcCtx.Err() != nil
		failure, err = finishStreamFailure(ctx, req, sink, err, req.ResumeToken)
		return err
	}

	// resume хранит последнюю целиком обработанную позицию. confirmed показывает,
	// что сервер принял подписку и срок установления уже снят.
	resume := req.ResumeToken
	confirmed := false
	for {
		// response содержит только очередной пакет, ограниченный настройкой gRPC.
		response := dynamicpb.NewMessage(method.Output())
		// receiveErr сообщает о завершении RPC либо об ошибке чтения ответа.
		receiveErr := stream.RecvMsg(response)
		rpcErr = receiveErr
		// received сохраняет факт доставки пакета независимо от состояния таймера первого ответа.
		received := receiveErr == nil
		if !confirmed {
			stopConnectTimer()
			if rpcCtx.Err() != nil {
				connectTimeout = ctx.Err() == nil
				receiveErr = rpcCtx.Err()
			}
			if received && logCtx != nil {
				a.logFirstStreamResponse(logCtx, time.Since(started), response.ProtoReflect())
			}
		}
		if received && ingresslog.Enabled(ctx, a.logger) {
			a.logStreamBatch(ctx, req, response.ProtoReflect())
		}
		if receiveErr != nil {
			failure, err = finishStreamFailure(ctx, req, sink, receiveErr, resume)
			return err
		}
		if !confirmed {
			// statusErr сообщает об отказе Manager принять подтверждение точной попытки.
			if statusErr := sink.Status(ctx, req.Token, core.ChatConnected, core.ChatReasonNone); statusErr != nil {
				return statusErr
			}
			confirmed = true
		}
		// ended опирается на данные площадки о завершении чата. emitErr означает, что пакет не обработан целиком.
		ended, emitErr := emitStreamBatch(ctx, req, sink, response.ProtoReflect())
		if emitErr != nil {
			// cancelErr показывает, что отменена сама попытка чтения.
			if cancelErr := ctx.Err(); cancelErr != nil {
				return cancelErr
			}
			if errors.Is(emitErr, core.ErrStale) {
				return &core.ChatReadRetry{ResumeToken: resume}
			}
			return emitErr
		}
		// next обновляет позицию после принятия сообщения Hub или учёта потери.
		// Отсутствующий либо чрезмерно большой токен оставляет прежнюю позицию.
		if next := protobufString(response, "next_page_token"); next != "" && validResumeToken(next) {
			resume = next
		}
		if ended {
			endedByResponse = true
			return sink.Status(ctx, req.Token, core.ChatFailed, core.ChatReasonEnded)
		}
	}
}

// logStreamBatch записывает каждый LiveChatMessage из response, включая отдельно
// переданный активный опрос. req содержит локальные идентификаторы чтения, ctx
// передаётся журналу. Ответ без элементов не создаёт записи о сообщении.
func (a *Adapter) logStreamBatch(ctx context.Context, req core.ChatReadRequest, response protoreflect.Message) {
	// items содержит все полученные сообщения пакета в порядке платформы.
	items := response.Get(protobufField(response, "items")).List()
	// index обозначает позицию полученного сообщения, включая пропускаемые лентой.
	for index := range items.Len() {
		a.logStreamItem(ctx, req, items.Get(index).Message())
	}
	// poll содержит отдельно доставленный LiveChatMessage активного опроса.
	if poll := response.Get(protobufField(response, "active_poll_item")).Message(); poll.IsValid() {
		a.logStreamItem(ctx, req, poll)
	}
}

// logStreamItem сохраняет item в protobuf, включая поля, неизвестные локальной схеме.
// При ошибке кодирования диагностика сохраняет причину без влияния на чтение req.
func (a *Adapter) logStreamItem(ctx context.Context, req core.ChatReadRequest, item protoreflect.Message) {
	// messageID берётся из сообщения до обработки содержимого.
	messageID := protobufString(item, "id")
	// data содержит сериализованный LiveChatMessage. err сообщает об ошибке его кодирования.
	data, err := proto.Marshal(item.Interface())
	if err != nil {
		ingresslog.Received(ctx, a.logger, req, messageID, slog.String("payload_error", err.Error()))
		return
	}
	ingresslog.Received(ctx, a.logger, req, messageID, logging.Binary("payload", data))
}

// streamContext создаёт дочерний контекст потока и таймер на timeout.
// Вторая функция отменяет RPC. Третья останавливает таймер, когда приходит
// первый ответ, либо дожидается уже начавшейся отмены. Обе вызываются при выходе.
func streamContext(parent context.Context, timeout time.Duration) (context.Context, context.CancelFunc, func()) {
	// ctx наследует отмену попытки, cancel прерывает в том числе блокирующий приём.
	ctx, cancel := context.WithCancel(parent)
	// timerDone закрывается сразу после отмены RPC по таймеру.
	timerDone := make(chan struct{})
	// timer ограничивает соединение и ожидание первого ответа одним интервалом.
	// Его функция отменяет RPC, если срок истекает до остановки таймера.
	timer := time.AfterFunc(timeout, func() {
		cancel()
		close(timerDone)
	})
	// stop ожидает только уже запущенную функцию таймера. Один вызов
	// sync.OnceFunc обслуживает подтверждение и отложенное освобождение.
	stop := sync.OnceFunc(func() {
		if !timer.Stop() {
			<-timerDone
		}
	})
	return ctx, cancel, stop
}

// startStream открывает один StreamList на connection по схеме method.
// req определяет чат и позицию продолжения, ctx содержит метаданные и отмену.
func startStream(ctx context.Context, connection *grpc.ClientConn, method protoreflect.MethodDescriptor, req core.ChatReadRequest) (grpc.ClientStream, error) {
	// stream принимает ответы после однократной отправки запроса. err передаёт исход
	// операции вызывающему коду, который заменяет диагностику безопасной причиной.
	stream, err := connection.NewStream(ctx, &grpc.StreamDesc{ServerStreams: true}, streamRPCPath)
	if err != nil {
		return nil, err
	}
	err = stream.SendMsg(buildStreamRequest(method, req.Key.ChannelID, req.ResumeToken))
	if errors.Is(err, io.EOF) {
		// Ошибка отправки от другой стороны приходит через первый RecvMsg.
		return stream, nil
	}
	if err != nil {
		return nil, err
	}
	if err = stream.CloseSend(); err != nil {
		return nil, err
	}
	return stream, nil
}

// emitStreamBatch обрабатывает response в порядке YouTube для точного req
// и его sink. Принятые Hub потери допускают продвижение позиции. Отзыв,
// отмена и прочие отказы, для которых потеря не учтена, прерывают пакет.
func emitStreamBatch(ctx context.Context, req core.ChatReadRequest, sink core.ChatAdapterSink, response protoreflect.Message) (bool, error) {
	// ended отмечает проверенную метку завершения эфира или событие конца чата.
	ended := streamTimestamp(protobufString(response, "offline_at")) != nil
	// items содержит сообщения текущего пакета от старых к новым.
	items := response.Get(protobufField(response, "items")).List()
	// index указывает позицию обрабатываемого события в данном пакете.
	for index := range items.Len() {
		// err сообщает об отмене даже между событиями, которые не требуют вызова sink.
		if err := ctx.Err(); err != nil {
			return false, err
		}
		// message содержит данные для ленты, chatEnded подтверждает управляющее событие.
		message, chatEnded := normalizeStreamItem(items.Get(index).Message(), req.Key.ChannelID)
		ended = ended || chatEnded
		if message.Kind == "" {
			continue
		}
		// err отделяет учтённое Hub переполнение от отзыва допуска и других отказов.
		err := sink.Message(ctx, req.Token, message)
		if errors.Is(err, core.ErrInvalid) {
			// Hub отклонил некорректное содержимое без учёта потери.
			err = sink.Gap(ctx, req.Token, core.ChatReasonUpstreamGap)
			if err != nil {
				return false, err
			}
			continue
		}
		if err != nil && !errors.Is(err, core.ErrNotReady) {
			return false, err
		}
	}
	return ended, ctx.Err()
}

// validResumeToken проверяет конечный размер и строковый тип токена value.
// Пустое значение обозначает начальное чтение. Остальные токены передаются без изменений.
func validResumeToken(value string) bool {
	return len(value) <= core.ChatResumeTokenBytes && utf8.ValidString(value) && !strings.ContainsRune(value, 0)
}

// finishStreamFailure передаёт sink безопасное состояние физической попытки и
// возвращает его классификацию для журнала вместе с результатом чтения. Сброс
// затрагивает только явно отвергнутую позицию из req. Если уже обработан пакет
// с новой позицией resume, она сохраняется.
func finishStreamFailure(ctx context.Context, req core.ChatReadRequest, sink core.ChatAdapterSink, err error, resume string) (streamFailure, error) {
	// cancelErr определяет отмену вызывающим кодом прежде, чем публикуется исход RPC.
	if cancelErr := ctx.Err(); cancelErr != nil {
		return streamFailure{}, cancelErr
	}
	// failure содержит только безопасный статус, срок ожидания и признак отказа токена.
	failure := classifyStreamFailure(status.Convert(err))
	if failure.invalidResume && req.ResumeToken != "" {
		failure.state, failure.reason = core.ChatRetrying, core.ChatReasonNetwork
		if resume == req.ResumeToken {
			// gapErr сообщает, был ли пробел записан для ещё действующей попытки.
			if gapErr := sink.Gap(ctx, req.Token, core.ChatReasonUpstreamGap); gapErr != nil {
				return failure, gapErr
			}
			resume = ""
			failure.reason = core.ChatReasonUpstreamGap
		}
	}
	// statusErr сообщает, принял ли Manager итог попытки. При отзыве статуса
	// в продолжающемся чтении сохраняется уже обработанная позиция.
	if statusErr := sink.Status(ctx, req.Token, failure.state, failure.reason); statusErr != nil {
		if errors.Is(statusErr, core.ErrStale) && ctx.Err() == nil {
			return failure, &core.ChatReadRetry{ResumeToken: resume, RetryAfter: failure.retryAfter}
		}
		return failure, statusErr
	}
	if failure.state == core.ChatRetrying {
		// cancelErr запрещает возвращать позицию, если попытку отозвали во время callback.
		if cancelErr := ctx.Err(); cancelErr != nil {
			return failure, cancelErr
		}
		return failure, &core.ChatReadRetry{ResumeToken: resume, RetryAfter: failure.retryAfter}
	}
	return failure, nil
}

// streamFailure содержит локальную классификацию ответа gRPC без текста и метаданных Google.
type streamFailure struct {
	// state и reason задают состояние источника и его публичное объяснение.
	state  core.ChatSourceState
	reason core.ChatReason
	// retryAfter содержит наибольшую допустимую задержку из RetryInfo.
	retryAfter time.Duration
	// invalidResume означает, что площадка указала на недействительный токен.
	invalidResume bool
}

// classifyStreamFailure выбирает безопасную причину по коду rpc и
// типизированным деталям. EOF без признаков завершения допускает возобновление.
func classifyStreamFailure(rpc *status.Status) streamFailure {
	// failure по умолчанию разрешает восстановление после транспортного отказа.
	failure := streamFailure{state: core.ChatRetrying, reason: core.ChatReasonNetwork}
	// code содержит стандартный код gRPC.
	code := rpc.Code()
	switch code {
	case codes.Unauthenticated:
		failure.state, failure.reason = core.ChatAuthRequired, core.ChatReasonCredentials
	case codes.PermissionDenied, codes.FailedPrecondition, codes.NotFound:
		failure.state, failure.reason = core.ChatFailed, core.ChatReasonUnavailable
	case codes.InvalidArgument, codes.Unimplemented:
		failure.state, failure.reason = core.ChatFailed, core.ChatReasonConfiguration
	case codes.ResourceExhausted:
		failure.reason = core.ChatReasonQuota
	}
	// detail содержит очередное типизированное расширение gRPC, value — его разобранное значение.
	for _, detail := range rpc.Details() {
		switch value := detail.(type) {
		case *errdetails.RetryInfo:
			// delay содержит рекомендованный Google интервал между попытками.
			if delay := value.GetRetryDelay(); delay != nil && delay.CheckValid() == nil {
				failure.retryAfter = max(failure.retryAfter, delay.AsDuration())
			}
		case *errdetails.ErrorInfo:
			failure.applyErrorInfo(code, value)
		}
	}
	return failure
}

// applyErrorInfo уточняет причину только по значению ErrorInfo,
// относящемуся к сервису YouTube и совместимому с исходным code.
func (f *streamFailure) applyErrorInfo(code codes.Code, info *errdetails.ErrorInfo) {
	if info.GetDomain() != "youtube.googleapis.com" && info.GetDomain() != "googleapis.com" {
		return
	}
	// service позволяет исключить детали, помеченные именем другой службы.
	if service := info.GetMetadata()["service"]; service != "" && service != "youtube.googleapis.com" {
		return
	}
	switch info.GetReason() {
	case "API_KEY_INVALID", "API_KEY_SERVICE_BLOCKED", "API_KEY_IP_ADDRESS_BLOCKED",
		"API_KEY_HTTP_REFERRER_BLOCKED", "API_KEY_ANDROID_APP_BLOCKED", "API_KEY_IOS_APP_BLOCKED":
		if code == codes.PermissionDenied || code == codes.InvalidArgument || code == codes.Unauthenticated {
			f.state, f.reason, f.invalidResume = core.ChatAuthRequired, core.ChatReasonCredentials, false
		}
	case "SERVICE_DISABLED":
		if code == codes.PermissionDenied {
			f.state, f.reason = core.ChatFailed, core.ChatReasonConfiguration
		}
	case "LIVE_CHAT_DISABLED", "liveChatDisabled":
		if code == codes.FailedPrecondition || code == codes.PermissionDenied {
			f.state, f.reason = core.ChatFailed, core.ChatReasonDisabled
		}
	case "LIVE_CHAT_ENDED", "liveChatEnded":
		if code == codes.FailedPrecondition || code == codes.PermissionDenied {
			f.state, f.reason = core.ChatFailed, core.ChatReasonEnded
		}
	case "PAGE_TOKEN_INVALID", "pageTokenInvalid", "invalidPageToken":
		if code == codes.InvalidArgument && f.state == core.ChatFailed {
			f.invalidResume = true
		}
	case "RATE_LIMIT_EXCEEDED", "RESOURCE_QUOTA_EXCEEDED", "rateLimitExceeded", "quotaExceeded":
		if code == codes.ResourceExhausted || code == codes.PermissionDenied {
			f.state, f.reason = core.ChatRetrying, core.ChatReasonQuota
		}
	}
}

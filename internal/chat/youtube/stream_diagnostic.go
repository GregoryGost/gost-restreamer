package youtube

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"time"

	"github.com/GregoryGost/gost-restreamer/internal/chat/diagnostic"
	"github.com/GregoryGost/gost-restreamer/internal/core"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/reflect/protoreflect"
)

// streamOperation обозначает метод LiveChatMessages.streamList в записях одной попытки.
const streamOperation = "streamList"

// logStreamStart записывает начало вызова и выбранные данные запроса до запуска
// таймера первого ответа. req задаёт чат и позицию, key уйдёт в метаданных gRPC.
func (a *Adapter) logStreamStart(ctx context.Context, req core.ChatReadRequest, key string) {
	diagnostic.Event(ctx, a.logger, slog.LevelDebug, "chat_provider_request", core.ChatYouTube, streamOperation,
		slog.String("phase", "start"), slog.String("result", "started"), slog.Int64("duration_ms", 0),
		slog.Group("request", slog.String("target", a.grpcTarget), slog.String("method", streamRPCPath),
			slog.String("live_chat_id", req.Key.ChannelID), slog.String("page_token", req.ResumeToken),
			slog.Group("metadata", slog.Any(apiKeyHeader, []string{key}))))
}

// logFirstStreamResponse записывает факт получения первого пакета, в том числе
// пустого. elapsed отсчитывается от начала RPC. Сообщения из response пишутся
// теми же отдельными записями, что и сообщения последующих пакетов.
func (a *Adapter) logFirstStreamResponse(ctx context.Context, elapsed time.Duration, response protoreflect.Message) {
	// items содержит список, из которого для события нужен только размер пакета.
	items := response.Get(protobufField(response, "items")).List()
	// poll показывает, есть ли в пакете отдельный активный опрос.
	poll := response.Get(protobufField(response, "active_poll_item")).Message()
	diagnostic.Event(ctx, a.logger, slog.LevelDebug, "chat_provider_request", core.ChatYouTube, streamOperation,
		slog.String("phase", "first_response"), slog.String("result", "received"),
		slog.Float64("duration_ms", float64(elapsed)/float64(time.Millisecond)),
		slog.Group("response", slog.Int("items_count", items.Len()), slog.Bool("active_poll_present", poll.IsValid()),
			slog.String("next_page_token", protobufString(response, "next_page_token")),
			slog.String("offline_at", protobufString(response, "offline_at"))))
}

// logStreamFinish записывает исход попытки после закрытия соединения. rpcErr
// сохраняет ошибку gRPC, readErr — причину локального возврата. Признаки
// connectTimeout и endedByResponse уточняют, чем остановлено чтение, если
// итоговый статус ещё не получен или не объясняет остановку.
func (a *Adapter) logStreamFinish(ctx context.Context, elapsed time.Duration, rpcErr, readErr error, failure streamFailure, connectTimeout, endedByResponse bool) {
	if a.logger == nil || !a.logger.Enabled(ctx, slog.LevelDebug) {
		return
	}
	// result обозначает итог чтения, reason поясняет тип завершения подписки.
	result, reason := "failed", string(failure.reason)
	switch {
	case endedByResponse:
		result, reason = "ended", string(core.ChatReasonEnded)
	case errors.Is(readErr, context.Canceled):
		result, reason = "canceled", "canceled"
	case errors.Is(readErr, context.DeadlineExceeded):
		result, reason = "timeout", "timeout"
	case connectTimeout:
		result, reason = "timeout", "connect_timeout"
	case errors.Is(rpcErr, io.EOF):
		result, reason = "disconnected", string(core.ChatReasonNetwork)
	case reason == "":
		reason = "local_failure"
	}
	// attrs объединяет длительность и причину с кодом и деталями, если их вернул gRPC.
	attrs := []slog.Attr{slog.String("phase", "finish"), slog.String("result", result),
		slog.String("reason", reason), slog.Float64("duration_ms", float64(elapsed)/float64(time.Millisecond))}
	if failure.retryAfter > 0 {
		attrs = append(attrs, slog.Int64("retry_after_ms", failure.retryAfter.Milliseconds()))
	}
	if rpcErr != nil {
		attrs = append(attrs, slog.String("error", rpcErr.Error()))
		if errors.Is(rpcErr, io.EOF) {
			// RecvMsg возвращает EOF, если RPC завершился с кодом OK. Сам чат при этом может продолжаться.
			attrs = append(attrs, slog.String("grpc_code", codes.OK.String()))
		} else if rpc, ok := status.FromError(rpcErr); ok {
			// rpc и ok подтверждают статус gRPC. Его полное сообщение и детали остаются в журнале.
			attrs = append(attrs, slog.String("grpc_code", rpc.Code().String()), slog.Group("response", slog.Any("status", rpc.Proto())))
		}
	} else if readErr != nil {
		attrs = append(attrs, slog.String("error", readErr.Error()))
	}
	diagnostic.Event(ctx, a.logger, slog.LevelDebug, "chat_provider_request", core.ChatYouTube, streamOperation, attrs...)
}

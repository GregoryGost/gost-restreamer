package youtube

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/GregoryGost/gost-restreamer/internal/chat/diagnostic"
	"github.com/GregoryGost/gost-restreamer/internal/core"
)

// restOperation определяет путь запроса и правила учета обнаружения.
type restOperation uint8

const (
	// restSearch начинает новый проход с проверкой общего темпа поиска.
	restSearch restOperation = iota
	// restSearchNext продолжает уже допущенный проход.
	restSearchNext
	// restSearchStartup начинает быстрый повтор после пустой выдачи при запуске источника.
	restSearchStartup
	// restSearchStartupNext запрашивает следующую страницу быстрого повтора.
	restSearchStartupNext
	// restVideos перепроверяет найденные видео с учётом общей квоты.
	restVideos
	// restKeyProbe проверяет полномочия через videos.list вне локальной квоты обнаружения.
	restKeyProbe
)

// search сообщает, что запрос относится к отдельной квоте search.list.
func (o restOperation) search() bool { return o == restSearch || o == restSearchNext || o.startup() }

// startup сообщает, что поисковая страница запрошена в пределах быстрого повтора.
func (o restOperation) startup() bool { return o == restSearchStartup || o == restSearchStartupNext }

// name возвращает имя метода YouTube, общее для страниц поиска и для обоих вариантов videos.list.
func (o restOperation) name() string {
	if o.search() {
		return "search.list"
	}
	return "videos.list"
}

// restFailure содержит только сведения, необходимые для безопасного статуса и повтора.
type restFailure struct {
	// reason содержит код причины либо пустое значение при успешном запросе.
	reason core.ChatReason
	// retryAfter задаёт нижнюю границу следующей попытки с учётом рассчитанных ограничений.
	retryAfter time.Duration
	// daily отмечает подтверждённое исчерпание суточной квоты Google.
	daily bool
	// sharedRate отмечает подтверждённое ограничение темпа сервиса для этой категории.
	sharedRate bool
}

// discovery переводит подтверждённый отказ REST в состояние Manager.
func (f restFailure) discovery() core.ChatDiscovery {
	// state выбирает жизненный цикл источника в зависимости от причины.
	state := core.ChatRetrying
	switch f.reason {
	case core.ChatReasonCredentials:
		state = core.ChatAuthRequired
	case core.ChatReasonConfiguration:
		state = core.ChatFailed
	case core.ChatReasonNoBroadcast, core.ChatReasonUnavailable, core.ChatReasonEnded:
		state = core.ChatWaitingChat
	}
	return core.ChatDiscovery{State: state, Reason: f.reason, RetryAfter: f.retryAfter}
}

// restPage задаёт общую форму успешного списочного ответа YouTube.
type restPage[T any] struct {
	// Items содержит список ресурсов. Отсутствие массива отделяется от пустой выдачи.
	Items []T `json:"items"`
	// NextPageToken указывает на продолжение выдачи, если оно существует.
	NextPageToken string `json:"nextPageToken"`
}

// googleRESTError содержит машинные поля ошибки Google, по которым адаптер
// определяет безопасный статус. Полное тело остаётся отдельным полем журнала.
type googleRESTError struct {
	// Error содержит кодовые причины в старом и новом форматах Google.
	Error struct {
		// Errors содержит причины формата YouTube Data API.
		Errors []struct {
			// Reason содержит машинный код отказа YouTube Data API.
			Reason string `json:"reason"`
		} `json:"errors"`
		// Details содержит типизированные сведения формата Google RPC JSON.
		Details []struct {
			// Type определяет схему сведения до чтения его причины.
			Type string `json:"@type"`
			// Domain определяет область машинного кода причины.
			Domain string `json:"domain"`
			// Reason содержит код ErrorInfo без текста сообщения.
			Reason string `json:"reason"`
		} `json:"details"`
	} `json:"error"`
}

// getREST выполняет одну операцию Google с ограничением времени и объёма.
// params кодируются в URL, key передаётся отдельным заголовком. result заполняется
// только для успешного статуса и корректного JSON. Временные и постоянные отказы
// превращаются в failure, через returnErr выходит только отмена контекста вызывающего.
// Запись использует уже прочитанное тело и создаётся после его закрытия и возврата
// сетевого слота. Вызывающая операция может отложить вывод до окончания всех запросов.
func (a *Adapter) getREST(ctx context.Context, operation restOperation, key string, params url.Values, result any) (failure restFailure, returnErr error) {
	// exchange накапливает запрос, ответ и наблюдаемый исход для записи после освобождения слота.
	var exchange diagnostic.HTTPExchange
	// started отмечает вызов HTTP-клиента, quotaWait хранит срок при отказе до вызова,
	// а bodyResult объясняет, почему тело непригодно для разбора.
	var started time.Time
	var quotaWait time.Duration
	var bodyResult string
	// observe ограничивает подготовку записи уровнем DEBUG.
	observe := a.logger != nil && a.logger.Enabled(ctx, slog.LevelDebug)
	if observe {
		// После закрытия тела и возврата слота функция фиксирует выполненный запрос
		// либо отказ квоты до передачи запроса HTTP-клиенту.
		defer func() {
			if exchange.Request != nil {
				exchange.Elapsed = time.Since(started)
				a.logREST(ctx, operation, exchange, failure, returnErr, bodyResult)
			} else if quotaWait > 0 {
				a.logLocalQuota(ctx, operation, quotaWait)
			}
		}()
	}
	// limited ограничивает ожидание слота и сетевой запрос. cancel освобождает таймер.
	limited, cancel := context.WithTimeout(ctx, a.limits.HTTPTimeout)
	defer cancel()
	select {
	case a.restSlots <- struct{}{}:
		// Callback возвращает слот после завершения запроса и закрытия тела.
		defer func() { <-a.restSlots }()
	case <-limited.Done():
		return restFailure{reason: core.ChatReasonNetwork}, ctx.Err()
	}
	// path выбирается из фиксированных операций и не зависит от URL из ответа.
	path := "/videos"
	if operation.search() {
		path = "/search"
	}
	// request содержит конечный GET. err сообщает о некорректном формировании запроса.
	request, err := http.NewRequestWithContext(limited, http.MethodGet, a.restBase+path+"?"+params.Encode(), nil)
	if err != nil {
		return restFailure{reason: core.ChatReasonConfiguration}, nil
	}
	request.Header.Set(apiKeyHeader, key)
	if limited.Err() != nil {
		return restFailure{reason: core.ChatReasonNetwork}, ctx.Err()
	}
	if quotaWait = a.quota.take(a.now(), operation); quotaWait > 0 {
		return restFailure{reason: core.ChatReasonQuota, retryAfter: quotaWait}, nil
	}
	if observe {
		started = time.Now()
		exchange.Request = request
	}
	// response открывает тело. err сохраняет исход HTTP-клиента для журнала.
	response, err := a.httpClient.Do(request)
	exchange.Response, exchange.Err = response, err
	if err != nil {
		exchange.Result = "transport_error"
		return restFailure{reason: core.ChatReasonNetwork}, ctx.Err()
	}
	// Callback освобождает соединение даже при повреждённом или чрезмерном теле.
	// Результат чтения определяется ReadAll и статусом, а тело открыто только для чтения.
	defer func() { _ = response.Body.Close() }()
	// maximum задаёт байтовую границу. Дополнительный байт выявляет превышение.
	maximum := int64(a.limits.UpstreamHTTPBytes)
	// body содержит ограниченный ответ. err сообщает о незавершённом чтении.
	body, err := io.ReadAll(io.LimitReader(response.Body, maximum+1))
	switch {
	case err != nil:
		bodyResult = "read_error"
		exchange.Err = err
	case int64(len(body)) > maximum:
		bodyResult = "too_large"
	default:
		exchange.ResponseBody = body
	}
	if ctx.Err() != nil {
		return restFailure{}, ctx.Err()
	}
	if bodyResult == "" && !utf8.Valid(body) {
		bodyResult = "invalid_utf8"
	}
	if bodyResult != "" {
		body = nil
	}
	if response.StatusCode != http.StatusOK {
		exchange.Result = "rejected"
		failure = classifyRESTFailure(operation, response.StatusCode, body)
		// now фиксирует момент получения отказа для абсолютных и относительных сроков.
		now := a.now()
		// headerDelay содержит рекомендацию сервиса, recognized отличает нулевую рекомендацию от её отсутствия.
		headerDelay, recognized := parseRetryAfter(response.Header.Get("Retry-After"), now)
		failure.retryAfter = headerDelay
		if observe && recognized {
			exchange.Attrs = append(exchange.Attrs, slog.Int64("retry_after_ms", headerDelay.Milliseconds()))
		}
		if failure.daily || failure.sharedRate {
			failure.retryAfter = a.quota.pause(now, operation, max(failure.retryAfter, a.limits.ReconnectMinBackoff), failure.daily)
		}
		return failure, nil
	}
	// decodeErr показывает, получил ли вызывающий корректный JSON в ожидаемом представлении.
	if decodeErr := json.Unmarshal(body, result); decodeErr != nil {
		exchange.Result = "invalid_response"
		switch bodyResult {
		case "read_error":
			exchange.Result = "transport_error"
		case "":
			exchange.Err = decodeErr
		}
		return restFailure{reason: core.ChatReasonNetwork}, nil
	}
	// page и ok отделяют успешный поиск без видео от пустых страниц других методов
	// и от ответа без обязательного массива items.
	if page, ok := result.(*restPage[searchItem]); observe && ok && (operation == restSearch || operation == restSearchStartup) &&
		page.Items != nil && len(page.Items) == 0 && page.NextPageToken == "" {
		exchange.Result = "empty"
	}
	return restFailure{}, nil
}

// logREST дополняет запись HTTP исходом разбора и рассчитанным сроком общей квоты.
// Рекомендация Retry-After добавляется отдельно при разборе ответа.
// При отмене returnErr завершает вызов даже после получения HTTP-ответа.
func (a *Adapter) logREST(ctx context.Context, operation restOperation, exchange diagnostic.HTTPExchange, failure restFailure, returnErr error, bodyResult string) {
	switch {
	case errors.Is(returnErr, context.DeadlineExceeded):
		exchange.Result = "timeout"
		exchange.Attrs = append(exchange.Attrs, slog.String("reason", "timeout"))
	case returnErr != nil:
		exchange.Result = "canceled"
		exchange.Attrs = append(exchange.Attrs, slog.String("reason", "canceled"))
	case failure.reason != core.ChatReasonNone:
		exchange.Attrs = append(exchange.Attrs, slog.String("reason", string(failure.reason)))
	case exchange.Result == "empty":
		exchange.Attrs = append(exchange.Attrs, slog.String("reason", string(core.ChatReasonNoBroadcast)))
	}
	if exchange.Err == nil {
		exchange.Err = returnErr
	}
	if failure.daily || failure.sharedRate {
		exchange.Attrs = append(exchange.Attrs, slog.Int64("quota_delay_ms", failure.retryAfter.Milliseconds()))
	}
	if failure.reason == core.ChatReasonQuota {
		exchange.Attrs = append(exchange.Attrs, slog.String("quota_scope", "google"))
		switch {
		case failure.daily:
			exchange.Attrs = append(exchange.Attrs, slog.String("quota_kind", "daily"))
		case failure.sharedRate:
			exchange.Attrs = append(exchange.Attrs, slog.String("quota_kind", "shared_rate"))
		}
	}
	if operation == restKeyProbe {
		exchange.Attrs = append(exchange.Attrs, slog.String("purpose", "key_probe"))
	}
	if bodyResult != "" {
		exchange.Attrs = append(exchange.Attrs, slog.String("body_result", bodyResult))
	}
	diagnostic.HTTP(ctx, a.logger, core.ChatYouTube, operation.name(), exchange)
}

// logLocalQuota фиксирует отказ до обращения к YouTube. retry задаёт оставшуюся
// паузу допуска, включая ранее подтверждённое ограничение Google, если оно ещё действует.
func (a *Adapter) logLocalQuota(ctx context.Context, operation restOperation, retry time.Duration) {
	diagnostic.Event(ctx, a.logger, slog.LevelDebug, "chat_provider_request_skipped", core.ChatYouTube, operation.name(),
		slog.String("result", "skipped"), slog.String("reason", string(core.ChatReasonQuota)),
		slog.String("quota_scope", "local"), slog.Int64("local_quota_delay_ms", retry.Milliseconds()))
}

// classifyRESTFailure проверяет машинные причины Google и сохраняет различие
// между исчерпанием суточной квоты, ограничением темпа и отсутствием полномочий.
// Код причины используется только для допустимых сочетаний с HTTP-статусом.
func classifyRESTFailure(operation restOperation, status int, body []byte) restFailure {
	// response содержит только диагностические коды, необходимые для классификации.
	var response googleRESTError
	if json.Unmarshal(body, &response) != nil {
		response = googleRESTError{}
	}
	// reason хранит наиболее точную распознанную причину и признак дневного отказа.
	var typed restFailure
	// detail содержит очередной код в формате YouTube Data API.
	for _, detail := range response.Error.Errors {
		typed = preferRESTReason(typed, googleReason(operation, status, detail.Reason))
	}
	// detail содержит очередное типизированное сведение Google.
	for _, detail := range response.Error.Details {
		if detail.Type == "type.googleapis.com/google.rpc.ErrorInfo" && (detail.Domain == "googleapis.com" || detail.Domain == "youtube.googleapis.com") {
			typed = preferRESTReason(typed, googleReason(operation, status, detail.Reason))
		}
	}
	if typed.reason != core.ChatReasonNone {
		return typed
	}
	switch status {
	case http.StatusTooManyRequests:
		return restFailure{reason: core.ChatReasonQuota}
	case http.StatusUnauthorized, http.StatusForbidden:
		return restFailure{reason: core.ChatReasonCredentials}
	case http.StatusBadRequest:
		return restFailure{reason: core.ChatReasonConfiguration}
	default:
		return restFailure{reason: core.ChatReasonNetwork}
	}
}

// googleReason распознаёт закрытый набор кодов YouTube и Google API.
// Подтверждение отсутствия видео относится только к videos.list по идентификаторам.
func googleReason(operation restOperation, status int, reason string) restFailure {
	switch status {
	case http.StatusForbidden, http.StatusTooManyRequests:
		switch reason {
		case "quotaExceeded", "dailyLimitExceeded", "QUOTA_EXCEEDED", "DAILY_LIMIT_EXCEEDED":
			return restFailure{reason: core.ChatReasonQuota, daily: true}
		case "servingLimitExceeded":
			return restFailure{reason: core.ChatReasonQuota, sharedRate: true}
		case "rateLimitExceeded", "userRateLimitExceeded", "concurrentLimitExceeded",
			"RATE_LIMIT_EXCEEDED", "USER_RATE_LIMIT_EXCEEDED":
			return restFailure{reason: core.ChatReasonQuota}
		case "channelClosed", "channelNotFound", "channelSuspended":
			if status == http.StatusForbidden && operation.search() {
				return restFailure{reason: core.ChatReasonConfiguration}
			}
		}
	case http.StatusBadRequest:
		switch reason {
		case "keyInvalid", "keyExpired", "API_KEY_INVALID", "API_KEY_EXPIRED":
			return restFailure{reason: core.ChatReasonCredentials}
		case "invalidPageToken":
			if operation == restSearchNext || operation == restSearchStartupNext {
				return restFailure{reason: core.ChatReasonNetwork}
			}
		}
	case http.StatusNotFound:
		if operation == restVideos && reason == "videoNotFound" {
			return restFailure{reason: core.ChatReasonNoBroadcast}
		}
	}
	return restFailure{}
}

// preferRESTReason отдаёт приоритет суточному отказу и общему ограничению темпа.
// При одинаковом приоритете остаётся первая подходящая причина в ответе.
func preferRESTReason(current, next restFailure) restFailure {
	if current.reason == core.ChatReasonNone || next.daily && !current.daily ||
		next.sharedRate && !current.daily && !current.sharedRate {
		return next
	}
	return current
}

// parseRetryAfter разбирает обе формы HTTP Retry-After и сообщает, была ли форма распознана.
// Прошедшая дата даёт ноль. Слишком большая длительность ограничивается представимым значением Go.
func parseRetryAfter(value string, now time.Time) (time.Duration, bool) {
	value = strings.TrimSpace(value)
	// seconds содержит задержку Google в секундах, err отличает её от HTTP-даты.
	if seconds, err := strconv.ParseUint(value, 10, 64); err == nil || errors.Is(err, strconv.ErrRange) {
		return time.Duration(min(seconds, uint64(math.MaxInt64/int64(time.Second)))) * time.Second, true
	}
	// until содержит абсолютный срок Google, err отмечает неподходящий формат.
	if until, err := http.ParseTime(value); err == nil {
		return max(until.Sub(now), 0), true
	}
	return 0, false
}

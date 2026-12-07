package twitch

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"time"
	"unicode/utf8"

	"github.com/GregoryGost/gost-restreamer/internal/chat/diagnostic"
	"github.com/GregoryGost/gost-restreamer/internal/core"
	"github.com/GregoryGost/gost-restreamer/internal/monitoring/logging"
)

// logEventSubDial различает успех Upgrade и отказ на его сетевой границе.
// response приносит фактические HTTP-заголовки, elapsed измеряет время Dial,
// а socketURL остаётся известным даже при отсутствии ответа.
func (a *Adapter) logEventSubDial(ctx context.Context, socketURL string, response *http.Response, elapsed time.Duration, err error) {
	if a.logger == nil || !a.logger.Enabled(ctx, slog.LevelDebug) {
		return
	}
	// request указывает на HTTP-запрос библиотеки, если он доступен через ответ.
	var request *http.Request
	if response != nil {
		request = response.Request
	}
	if request == nil {
		request, _ = http.NewRequestWithContext(ctx, http.MethodGet, socketURL, nil)
	}
	diagnostic.HTTP(ctx, a.logger, a.Provider(), "eventsub.websocket.dial", diagnostic.HTTPExchange{
		Request: request, Response: response, Elapsed: elapsed, Err: err,
	})
}

// logEventSubWelcome записывает результат проверки приветствия с исходным wire.
// sessionID появляется только после проверки, а err объясняет отказ до Helix.
func (a *Adapter) logEventSubWelcome(ctx context.Context, socketURL string, wire []byte, sessionID string, elapsed time.Duration, err error) {
	if a.logger == nil || !a.logger.Enabled(ctx, slog.LevelDebug) {
		return
	}
	// attrs содержит известный адрес и время ожидания первого сообщения сокета.
	attrs := []slog.Attr{slog.Group("request", slog.String("url", socketURL)),
		slog.Float64("duration_ms", float64(elapsed)/float64(time.Millisecond))}
	if wire != nil {
		// body сохраняет байты приветствия обратимо, в том числе при повреждённом тексте.
		body := logging.Binary("body", wire)
		if utf8.Valid(wire) {
			body = slog.String("body", string(wire))
		}
		attrs = append(attrs, slog.Group("response", body))
	}
	switch {
	case err == nil:
		attrs = append(attrs, slog.String("result", "confirmed"), slog.String("provider_session_id", sessionID))
	case errors.Is(err, context.Canceled):
		attrs = append(attrs, slog.String("result", "canceled"), slog.String("error", err.Error()))
	case errors.Is(err, context.DeadlineExceeded):
		attrs = append(attrs, slog.String("result", "timeout"), slog.String("error", err.Error()))
	default:
		attrs = append(attrs, slog.String("result", "failed"), slog.String("error", err.Error()))
	}
	diagnostic.Event(ctx, a.logger, slog.LevelDebug, "chat_provider_request", a.Provider(), "eventsub.welcome", attrs...)
}

// logHelixSubscription записывает исход сверки полученного ответа HTTP 202
// с точным запросом. Только успешная сверка даёт subscriptionID для чтения.
func (a *Adapter) logHelixSubscription(ctx context.Context, sessionID, subscriptionID, reason string) {
	// attrs связывает проверку с сокетом, указанным в запросе Helix.
	attrs := []slog.Attr{slog.Int("http_status", http.StatusAccepted), slog.String("provider_session_id", sessionID)}
	if reason == "" {
		attrs = append(attrs, slog.String("result", "confirmed"), slog.String("subscription_id", subscriptionID))
	} else {
		attrs = append(attrs, slog.String("result", "rejected"), slog.String("reason", reason))
	}
	diagnostic.Event(ctx, a.logger, slog.LevelDebug, "chat_provider_subscription", a.Provider(), "helix.eventsub.subscribe", attrs...)
}

// logOAuthResponseFailure объясняет, почему тело успешного HTTP-ответа
// operation нельзя принять. Сетевой обмен уже записан с исходным телом.
func (a *Adapter) logOAuthResponseFailure(ctx context.Context, operation, reason string) {
	diagnostic.Event(ctx, a.logger, slog.LevelDebug, "chat_provider_validation", a.Provider(), operation,
		slog.Int("http_status", http.StatusOK), slog.String("result", "rejected"), slog.String("reason", reason))
}

// logEventSubDisconnect записывает причину фактической потери чтения. cause
// содержит исходный сбой WebSocket, если транспорт сообщил подробности.
func (a *Adapter) logEventSubDisconnect(ctx context.Context, subscription eventSubSubscription, reason core.ChatReason, cause error) {
	if ctx.Err() != nil || a.logger == nil || !a.logger.Enabled(ctx, slog.LevelDebug) {
		return
	}
	// attrs связывает потерю с точными сеансом и подпиской площадки.
	attrs := []slog.Attr{slog.String("provider_session_id", subscription.Transport.SessionID),
		slog.String("subscription_id", subscription.ID), slog.String("result", "failed"), slog.String("reason", string(reason))}
	if cause != nil {
		attrs = append(attrs, slog.String("error", cause.Error()))
	}
	diagnostic.Event(ctx, a.logger, slog.LevelDebug, "chat_provider_disconnection", a.Provider(), "eventsub.disconnect", attrs...)
}

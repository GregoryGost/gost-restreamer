package vkvideolive

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/GregoryGost/gost-restreamer/internal/chat/diagnostic"
	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
)

// logSocketDial записывает исход HTTP Upgrade. headers известны до сетевого
// обращения, а response показывает фактические запрос и ответ, если они доступны.
func (a *Adapter) logSocketDial(ctx context.Context, headers http.Header, response *http.Response, elapsed time.Duration, err error) {
	if a.logger == nil || !a.logger.Enabled(ctx, slog.LevelDebug) {
		return
	}
	// request указывает на HTTP-запрос библиотеки, если он доступен через ответ.
	var request *http.Request
	if response != nil {
		request = response.Request
	}
	if request == nil {
		request, _ = http.NewRequestWithContext(ctx, http.MethodGet, a.socketURL, nil)
		if request != nil {
			request.Header = headers
		}
	}
	diagnostic.HTTP(ctx, a.logger, a.Provider(), "centrifugo.websocket.dial", diagnostic.HTTPExchange{
		Request: request, Response: response, Elapsed: elapsed, Err: err,
	})
}

// logDevAPIResponseFailure объясняет, почему тело успешного HTTP-ответа
// operation нельзя принять. Сетевой обмен уже записан с исходным телом.
func (a *Adapter) logDevAPIResponseFailure(ctx context.Context, operation, reason string) {
	diagnostic.Event(ctx, a.logger, slog.LevelDebug, "chat_provider_validation", a.Provider(), operation,
		slog.Int("http_status", http.StatusOK), slog.String("result", "rejected"), slog.String("reason", reason))
}

// sendSocketCommand отправляет message на текущий сокет s в срок ctx.
// При DEBUG сохраняет фактические параметры команды для сопоставления с ACK.
// Если отправка не удалась, завершает запись сразу с исходной ошибкой сокета.
func (a *Adapter) sendSocketCommand(ctx context.Context, s *socketSession, message command) error {
	if a.logger != nil && a.logger.Enabled(ctx, slog.LevelDebug) {
		s.commandAt = time.Now()
		s.sentCommand = message
	}
	// err сообщает исход передачи JSON библиотеке WebSocket.
	err := wsjson.Write(ctx, s.conn, message)
	if err != nil {
		a.logSocketCommand(ctx, s, nil, socketErrorResult(err), "write_failed", slog.String("error", err.Error()))
	}
	return err
}

// logSocketCommand записывает один исход ранее отправленной команды s, включая
// исходный ответ wire, если он есть. result отражает проверку ответа, reason и
// details уточняют отказ или идентичность подтверждённого сеанса площадки.
func (a *Adapter) logSocketCommand(ctx context.Context, s *socketSession, wire []byte, result, reason string, details ...slog.Attr) {
	if s.commandAt.IsZero() {
		return
	}
	// operation выбирает этап по команде, отправленной на этот сокет.
	operation := "centrifugo.connect"
	if s.sentCommand.ID == subscribeID {
		operation = "centrifugo.subscribe"
	}
	// attrs связывает проверку с каналом и исходными полями команды.
	attrs := []slog.Attr{
		slog.String("provider_channel", s.channel), slog.String("result", result),
		slog.Float64("duration_ms", float64(time.Since(s.commandAt))/float64(time.Millisecond)),
		slog.Group("request", slog.Any("body", s.sentCommand)),
	}
	if wire != nil {
		attrs = append(attrs, slog.Group("response", slog.String("body", string(wire))))
	}
	if reason != "" {
		attrs = append(attrs, slog.String("reason", reason))
	}
	s.commandAt, s.sentCommand = time.Time{}, command{}
	diagnostic.Event(ctx, a.logger, slog.LevelDebug, "chat_provider_request", a.Provider(), operation, append(attrs, details...)...)
}

// logSocketEnd сохраняет полную управляющую посылку wire, которая прекращает
// чтение канала s. kind различает выход из соединения и отзыв подписки по code.
func (a *Adapter) logSocketEnd(ctx context.Context, s *socketSession, kind string, code int, wire []byte) {
	if a.logger == nil || !a.logger.Enabled(ctx, slog.LevelDebug) {
		return
	}
	diagnostic.Event(ctx, a.logger, slog.LevelDebug, "chat_provider_disconnection", a.Provider(), "centrifugo.disconnect",
		slog.String("provider_channel", s.channel), slog.String("reason", kind), slog.Int("protocol_code", code),
		slog.Group("response", slog.String("body", string(wire))))
}

// logSocketReadError записывает разрыв сокета s по исходной транспортной
// ошибке err. Код Close появляется, только если его передал WebSocket.
func (a *Adapter) logSocketReadError(ctx context.Context, s *socketSession, err error) {
	if a.logger == nil || !a.logger.Enabled(ctx, slog.LevelDebug) {
		return
	}
	// attrs сохраняет фактическую ошибку и её безопасную доменную классификацию.
	attrs := []slog.Attr{slog.String("provider_channel", s.channel), slog.String("error", err.Error()),
		slog.String("result", socketErrorResult(err)), slog.String("reason", string(socketReadFailure(err).reason))}
	// code содержит код Close либо -1, если сокет закрылся без кадра Close.
	if code := websocket.CloseStatus(err); code >= 0 {
		attrs = append(attrs, slog.Int("close_code", int(code)))
	}
	diagnostic.Event(ctx, a.logger, slog.LevelDebug, "chat_provider_disconnection", a.Provider(), "centrifugo.disconnect", attrs...)
}

// socketErrorResult отличает отмену ctx или истёкший срок в err от сетевой ошибки.
func socketErrorResult(err error) string {
	switch {
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	default:
		return "failed"
	}
}

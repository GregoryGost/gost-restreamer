package twitch

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"log/slog"

	"github.com/GregoryGost/gost-restreamer/internal/chat/ingresslog"
	"github.com/GregoryGost/gost-restreamer/internal/core"
)

// logEventSubFrame записывает точный JSON payload.event из wire, если конверт
// описывает уведомление о сообщении Twitch. Запись относится к читателю req
// и происходит до сверки подписки и преобразования сообщения для ленты.
func (a *Adapter) logEventSubFrame(ctx context.Context, req core.ChatReadRequest, wire []byte) {
	if !ingresslog.Enabled(ctx, a.logger) {
		return
	}
	// frame определяет вид уведомления и сохраняет значение payload.event в исходной форме.
	var frame struct {
		// Metadata содержит признаки сообщения чата. Остальные поля проверяет обработчик протокола.
		Metadata struct {
			// Kind отличает уведомление от управляющего события.
			Kind string `json:"message_type"`
			// Type отличает сообщения чата от других уведомлений EventSub.
			Type string `json:"subscription_type"`
		} `json:"metadata"`
		// Payload содержит сообщение при доставке уведомления о чате.
		Payload struct {
			// Event сохраняет JSON сообщения без преобразования его полей.
			Event jsontext.Value `json:"event"`
		} `json:"payload"`
	}
	if json.Unmarshal(wire, &frame) != nil || frame.Metadata.Kind != "notification" ||
		frame.Metadata.Type != chatSubscriptionType {
		return
	}
	// event содержит само сообщение Twitch с полями, неизвестными приложению.
	event := frame.Payload.Event
	if len(event) == 0 || event.Kind() == 'n' {
		return
	}
	// identity извлекает только ID сообщения чата. Остальные поля остаются в исходном JSON.
	var identity struct {
		// ID берётся из сообщения, поскольку ID конверта обозначает доставку EventSub.
		ID string `json:"message_id"`
	}
	_ = json.Unmarshal(event, &identity)
	ingresslog.Received(ctx, a.logger, req, identity.ID, slog.String("payload", string(event)))
}

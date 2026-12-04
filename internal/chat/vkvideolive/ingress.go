package vkvideolive

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"

	"github.com/GregoryGost/gost-restreamer/internal/chat/ingresslog"
	"github.com/GregoryGost/gost-restreamer/internal/core"
)

// logFramePublications перебирает строки уже доставленного кадра data, прежде
// чем обработчик применит ACK, отписку или отключение. req связывает каждую
// запись с сессией читателя. При выключенном DEBUG кадр не разбирается повторно.
func (a *Adapter) logFramePublications(ctx context.Context, req core.ChatReadRequest, data []byte) {
	if !ingresslog.Enabled(ctx, a.logger) {
		return
	}
	// line содержит очередную JSON-запись Centrifugo из текстового кадра.
	for line := range bytes.SplitSeq(data, []byte{'\n'}) {
		line = bytes.TrimSpace(line)
		// reply ищет публикацию, сохраняя данные push.pub.data до разбора по формату чата.
		var reply struct {
			// Push содержит данные, которые площадка отправила поверх протокола Centrifugo.
			Push struct {
				// Publication содержит полезную нагрузку публикации чата.
				Publication struct {
					// Data сохраняет исходный JSON публикации VK Видео Live.
					Data json.RawMessage `json:"data"`
				} `json:"pub"`
			} `json:"push"`
		}
		if len(line) != 0 && line[0] == '{' && json.Unmarshal(line, &reply) == nil &&
			len(reply.Push.Publication.Data) != 0 {
			a.logPublication(ctx, req, reply.Push.Publication.Data)
		}
	}
}

// logPublication записывает исходный JSON raw для чтения req с включённым DEBUG.
// Журнал получает обе формы сообщения, включая скрытые и удалённые публикации,
// до обработки флагов видимости и частей сообщения.
func (a *Adapter) logPublication(ctx context.Context, req core.ChatReadRequest, raw json.RawMessage) {
	// publication отличает сообщения чата от других событий, не проверяя форму их содержимого.
	var publication struct {
		// Type содержит имя события в публикации VK Видео Live.
		Type string `json:"type"`
		// Data содержит тело публикации, из которого можно извлечь ID для связи записей.
		Data json.RawMessage `json:"data"`
	}
	if json.Unmarshal(raw, &publication) != nil || publication.Type != "message" && publication.Type != "message_v8" {
		return
	}
	// identity извлекает идентификатор из полученного сообщения, когда площадка его передала.
	var identity struct {
		// ID сохраняет строковое или числовое значение без округления.
		ID json.RawMessage `json:"id"`
	}
	_ = json.Unmarshal(publication.Data, &identity)
	ingresslog.Received(ctx, a.logger, req, identifier(identity.ID), slog.String("payload", string(raw)))
}

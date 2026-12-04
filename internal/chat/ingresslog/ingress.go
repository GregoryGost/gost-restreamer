// Package ingresslog задаёт общий формат локальных записей о полученных сообщениях чата.
package ingresslog

import (
	"context"
	"log/slog"

	"github.com/GregoryGost/gost-restreamer/internal/core"
)

// Enabled проверяет, принимает ли logger уровень DEBUG для текущего чтения ctx.
// Адаптеры проверяют уровень до подготовки полной полезной нагрузки.
func Enabled(ctx context.Context, logger *slog.Logger) bool {
	return logger != nil && logger.Enabled(ctx, slog.LevelDebug)
}

// Received пишет payload сообщения в представлении площадки и связывает его с чтением req.
// messageID берётся из самого сообщения и может быть пустым. Вызывающий заранее проверяет
// уровень logger и передаёт ctx текущего чтения.
func Received(ctx context.Context, logger *slog.Logger, req core.ChatReadRequest, messageID string, payload slog.Attr) {
	logger.LogAttrs(ctx, slog.LevelDebug, "chat_message_received",
		slog.String("component", "chat"),
		slog.String("provider", string(req.Key.Provider)),
		slog.String("stream_id", string(req.StreamID)),
		slog.String("session_id", string(req.Key.Session.SessionID)),
		slog.String("channel_id", req.Key.ChannelID),
		slog.String("provider_message_id", messageID), payload,
	)
}

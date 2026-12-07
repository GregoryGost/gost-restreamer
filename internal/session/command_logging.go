package session

import (
	"context"
	"errors"
	"log/slog"

	"github.com/GregoryGost/gost-restreamer/internal/core"
)

// logCommandError связывает отказ локального этапа operation с исходной квитанцией c и, если
// получена, выданной попыткой f. Долговечный исход квитанции записывается отдельно.
func (m *Manager) logCommandError(ctx context.Context, c core.CommandReceipt, f core.ExecutionFence, operation string, err error) {
	if err == nil {
		return
	}
	// level и outcome описывают локальный отказ или отмену ожидания. Периодическое продолжение
	// работает с прежней квитанцией и сообщает свои ошибки на DEBUG.
	level, outcome := slog.LevelWarn, "stage_failed"
	if errors.Is(err, context.Canceled) {
		level, outcome = slog.LevelDebug, "stage_canceled"
	} else if operation == "continue_control" {
		level = slog.LevelDebug
	}
	// attrs содержит тип команды, её точную идентичность и исход локального этапа.
	attrs := []slog.Attr{
		slog.String("component", "session"), slog.String("operation", operation),
		slog.String("command_kind", string(c.Kind)), slog.String("outcome", outcome),
		slog.String("request_id", c.RequestID), slog.String("command_id", string(c.ID)),
		slog.String("session_id", string(c.SessionID)), slog.Any("error", err),
	}
	if f.Attempt != 0 {
		attrs = append(attrs, slog.Uint64("attempt", f.Attempt))
	}
	if c.Kind == core.CommandStartSession {
		attrs = append(attrs, slog.String("stream_id", string(c.TargetID)))
	}
	if c.OutputID != "" {
		attrs = append(attrs, slog.String("output_id", string(c.OutputID)))
	}
	// reason содержит известную доменную причину и доказанные ею идентификаторы.
	if reason := core.FailureReasonFrom(err); reason != nil {
		attrs = append(attrs, slog.String("reason", string(reason.Code)))
		if reason.Context.DestinationID != "" {
			attrs = append(attrs, slog.String("destination_id", string(reason.Context.DestinationID)))
		}
	}
	m.config.Logger.LogAttrs(ctx, level, "session_operation", attrs...)
}

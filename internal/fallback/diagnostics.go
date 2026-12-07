package fallback

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/GregoryGost/gost-restreamer/internal/core"
)

// preparationOperation определяет операцию по признаку повторной подготовки исходника.
func preparationOperation(rebuild bool) string {
	if rebuild {
		return "rebuild"
	}
	return "upload"
}

// logPreparationAdmission пишет отказ резервирования после выхода из транзакции
// и снятия блокировки Manager. Идентификатор поколения доступен при неоднозначной записи.
func (m *Manager) logPreparationAdmission(ctx context.Context, request core.PreparationRequest, failure error) {
	// fields содержит идентификатор запрошенной заглушки и фактическую причину отказа.
	fields := []slog.Attr{slog.String("component", "fallback"), slog.String("operation", preparationOperation(request.Rebuild)),
		slog.String("stage", "reserve"), slog.String("asset_id", string(request.AssetID)), slog.String("error", failure.Error())}
	// level и result отличают штатный отказ допуска от отменённого или неподтверждённого запроса.
	level, result := slog.LevelWarn, "rejected"
	// uncertain содержит квитанцию ранее назначенного поколения, а ok подтверждает наличие квитанции.
	if uncertain, ok := errors.AsType[*PreparationError](failure); ok && uncertain != nil {
		fields = append(fields, slog.String("generation_id", string(uncertain.GenerationID)))
		level, result = slog.LevelError, "reservation_unconfirmed"
	} else if errors.Is(failure, context.Canceled) {
		level, result = slog.LevelDebug, "canceled"
	} else if errors.Is(failure, context.DeadlineExceeded) {
		result = "timeout"
	}
	m.config.Logger.LogAttrs(ctx, level, "fallback_preparation", append(fields, slog.String("result", result))...)
}

// logPreparationResult связывает начало и итог с принятым поколением и выданной попыткой.
// Пишет обе записи после завершения работы. startedAt отмечает реальное начало даже при
// отложенном выводе. Публикация и подтверждение очистки остаются разными полями.
func (m *Manager) logPreparationResult(ctx context.Context, operation, stage string, startedAt time.Time, attempt uint64, result Result) {
	// level и outcome описывают итог фонового задания после отложенной очистки.
	level, outcome := slog.LevelInfo, "published"
	// published учитывает публикацию как по прямому результату, так и по послезаписной сверке.
	published := result.Generation.State == core.PreparationPublished
	switch {
	case result.Err == nil:
	case published:
		level, outcome = slog.LevelError, "published_with_error"
	case errors.Is(result.Err, ErrCleanupPending):
		level, outcome = slog.LevelError, "cleanup_pending"
	case errors.Is(result.Err, context.DeadlineExceeded):
		level, outcome = slog.LevelWarn, "timeout"
	case errors.Is(result.Err, context.Canceled):
		level, outcome = slog.LevelDebug, "canceled"
	default:
		level, outcome = slog.LevelError, "failed"
	}
	// elapsed измеряет фактическую подготовку до синхронного вывода первой записи.
	elapsed := time.Since(startedAt).Milliseconds()
	m.config.Logger.InfoContext(ctx, "fallback_preparation", "component", "fallback", "operation", operation,
		"result", "started", "stage", "admission", "asset_id", result.Generation.AssetID,
		"generation_id", result.Generation.ID, "started_at", startedAt)
	m.config.Logger.Log(ctx, level, "fallback_preparation", "component", "fallback", "operation", operation,
		"result", outcome, "stage", stage, "asset_id", result.Generation.AssetID, "generation_id", result.Generation.ID,
		"attempt", attempt, "duration_ms", elapsed, "published", published,
		"cleanup_confirmed", result.Clean, "error", result.Err)
}

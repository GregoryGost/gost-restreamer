package session

import (
	"context"
	"log/slog"

	"github.com/GregoryGost/gost-restreamer/internal/core"
)

// logCleanupError записывает полную причину сбоя operation и идентификаторы очищаемой сессии.
// ctx передаётся обработчику журнала даже после истечения срока очистки.
func (n *sessionNode) logCleanupError(ctx context.Context, operation string, failure error) {
	n.mu.Lock()
	// streamID содержит поток, если Session успела прочитать его при инициализации.
	streamID := n.streamID
	n.mu.Unlock()
	n.manager.config.Logger.ErrorContext(ctx, "session_operation", "component", "session",
		"operation", operation, "reason", "cleanup_failed", "stream_id", streamID, "session_id", n.id, "error", failure)
}

// logStopped записывает штатную остановку запущенной Session после успешной очистки и сверки
// принятого Stop с исходным исполнением. Сверка имеет собственный срок и сохраняет значения ctx.
// Если компенсация ещё не подтверждена, finishRetirement проверит итог после её завершения.
func (n *sessionNode) logStopped(ctx context.Context) {
	select {
	case <-n.startupDone:
		if n.startupErr != nil {
			return
		}
	default:
		return
	}
	// logger принимает итоговую запись. При выключенном INFO сверка для журнала не нужна.
	logger := n.manager.config.Logger
	if !logger.Enabled(ctx, slog.LevelInfo) {
		return
	}
	n.mu.Lock()
	// ready требует успешной очистки и известного результата завершения, если была компенсация.
	ready := n.cleanupClean && !n.retirementNeeded && !n.compensated
	// fence фиксирует исходное выполнение, жизненный цикл которого повышается при принятии Stop.
	fence := n.fence
	n.mu.Unlock()
	if !ready {
		return
	}
	// verify даёт независимый срок чтения, если физическая очистка исчерпала свой срок.
	// cancel освобождает таймер после сверки.
	verify, cancel := context.WithTimeout(context.WithoutCancel(ctx), n.manager.config.OperationTimeout)
	defer cancel()
	// current содержит состояние той же Session после очистки. err сообщает об отказе сверки.
	current, err := n.manager.config.Core.GetSession(verify, n.id)
	if err != nil || current.Incarnation != fence.Incarnation || current.Lifecycle != fence.Lifecycle+1 ||
		(current.State != core.SessionStopping && current.State != core.SessionStopped) {
		return
	}
	n.stoppedLog.Do(func() {
		// Записывает один подтверждённый итог, даже если его обнаружили очистка и сверка исполнения.
		logger.InfoContext(ctx, "session_stopped", "component", "session", "operation", "stop",
			"reason", "stop_confirmed", "stream_id", current.StreamID, "session_id", current.ID)
	})
}

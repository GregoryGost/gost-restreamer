package app

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/GregoryGost/gost-restreamer/internal/storage"
)

// startupObservations сохраняет факты сборки, достаточные для её промежуточных записей.
type startupObservations struct {
	// startedAt отмечает начало получения компонентов после обязательной диагностики конфигурации.
	startedAt time.Time
	// recovery содержит результат вызванного восстановления либо нулевое значение до вызова.
	recovery storage.RecoveryResult
}

// acquireStore открывает SQLite, закрепляет её владельца и сохраняет в recovery наблюдённый
// итог восстановления после выхода из транзакции. open принадлежит сборке приложения.
func (a *Application) acquireStore(ctx context.Context, open func(context.Context, string, storage.Options) (*storage.Store, error), recovery *storage.RecoveryResult) error {
	// options задаёт бюджеты SQLite и передаёт сборке результат без вывода внутри открытия.
	options := a.config.StorageOptions()
	options.ObserveRecovery = func(result storage.RecoveryResult) {
		// Сохраняет результат завершённой операции для записи после закрепления владельца.
		*recovery = result
	}
	// err содержит итог получения хранилища независимо от факта вызова восстанавливающей транзакции.
	var err error
	a.store, err = open(ctx, a.config.DatabasePath(), options)
	if a.store != nil {
		a.owners.store = sharedOwner("store", func(context.Context) error {
			// Закрывает общее хранилище после завершения его пользователей.
			return a.store.Close()
		})
	}
	if recovery.Err != nil {
		a.startupStage = "storage_recovery"
	}
	return err
}

// publishStartupObservations запускает единственную промежуточную запись фактов сборки
// после её результата. Задержка журнала не удерживает выдачу Application. Shutdown
// ждёт эту операцию и предыдущую стартовую запись, если она ещё выполнялась.
func (a *Application) publishStartupObservations(ctx context.Context, observed startupObservations) {
	if a.sink == nil || observed.startedAt.IsZero() {
		return
	}
	// previous хранит обязательную запись приоритета конфигурации или application_started,
	// если она осталась незавершённой после возврата сборки.
	previous := a.startupLog
	a.startupLog = startOperation(func() stopResult {
		// Продолжает вывод после предыдущей записи, сохраняя наблюдённый исход независимо от ctx.Err().
		if previous != nil {
			<-previous.done
		}
		// logger направляет все записи сборки в тот же прямой журнал приложения.
		logger := a.sink.Logger()
		logger.InfoContext(ctx, "application_starting", "component", "app", "operation", "startup",
			"result", "started", "started_at", observed.startedAt)
		if observed.recovery.Incarnation != "" {
			// level и result отражают фактическое состояние восстановления.
			level, result := lifecycleResult(observed.recovery.Err)
			logger.Log(ctx, level, "storage_recovery", "component", "storage", "operation", "recover",
				"incarnation", observed.recovery.Incarnation, "duration_ms", observed.recovery.Elapsed.Milliseconds(),
				"result", result, "error", observed.recovery.Err)
		}
		return stopResult{joined: true}
	})
}

// lifecycleResult выбирает уровень и исход для завершившейся операции приложения.
func lifecycleResult(err error) (slog.Level, string) {
	switch {
	case err == nil:
		return slog.LevelInfo, "succeeded"
	case errors.Is(err, context.DeadlineExceeded):
		return slog.LevelWarn, "timeout"
	case errors.Is(err, context.Canceled):
		return slog.LevelDebug, "canceled"
	default:
		return slog.LevelError, "failed"
	}
}

// appendShutdownLog связывает write с предыдущей записью остановки. Горутина
// ждёт её завершения до обращения к журналу, а вызывающий продолжает остановку.
// Возвращает true, когда запись передана наблюдаемой операции.
func (a *Application) appendShutdownLog(write func()) bool {
	if a.sink == nil || a.owners.logger == nil || a.owners.logger.current != nil {
		return false
	}
	// previous указывает на последний вывод остановки либо ещё не присоединённую запись запуска.
	previous := a.shutdownLog
	if previous == nil {
		previous = a.startupLog
	}
	a.shutdownLog = startOperation(func() stopResult {
		// Дожидается прежней записи отдельно от остановки компонентов и затем пишет новое событие.
		if previous != nil {
			<-previous.done
		}
		write()
		return stopResult{joined: true}
	})
	return true
}

// logShutdown передаёт один подтверждённый или промежуточный исход остановки в журнал.
// Возвращает true, если получатель ещё доступен и запись начата.
func (a *Application) logShutdown(ctx context.Context, stage, result string, level slog.Level, failure error) bool {
	// incarnation связывает остановку с запуском, если приложение успело открыть хранилище.
	var incarnation string
	if a.store != nil {
		incarnation = a.store.Incarnation()
	}
	return a.appendShutdownLog(func() {
		// Передаёт неизменяемые диагностические поля, даже если исходный срок ожидания уже истёк.
		a.sink.Logger().Log(ctx, level, "application_shutdown", "component", "app", "operation", "shutdown",
			"stage", stage, "result", result, "incarnation", incarnation, "error", failure)
	})
}

// shutdownPending возвращает прежний неподтверждённый исход и один раз запоминает
// его запись, чтобы следующие попытки остановки дождались того же вывода.
func (a *Application) shutdownPending(ctx context.Context, stage string, cause error) error {
	// failure объединяет уже наблюдённые отказы с причиной незавершённого ожидания.
	failure := errors.Join(errors.Join(a.errors...), ErrPending, ctx.Err(), cause)
	if !a.shutdownPendingLogged {
		a.shutdownPendingLogged = a.logShutdown(ctx, stage, "pending", slog.LevelWarn, failure)
	}
	return failure
}

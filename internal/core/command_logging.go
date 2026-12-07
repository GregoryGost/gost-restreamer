package core

import (
	"context"
	"errors"
	"log/slog"
)

// commandLogKey хранит в контексте получателя событий команд.
type commandLogKey struct{}

// commandLogSink выводит записи операции в выбранный журнал либо передаёт их внешнему владельцу,
// который ждёт снятия блокировки или окончания связанных шагов.
type commandLogSink struct {
	// logger принимает подтверждённые записи после возврата UnitOfWork.
	logger *slog.Logger
	// delayed указывает на снимки одного связанного участка, который обрабатывает один владелец.
	delayed *[]commandLogEntry
}

// commandLogEntry сохраняет выбранные для диагностики поля сделанного перехода квитанции.
type commandLogEntry struct {
	// phase называет этап, на котором подтверждается переход.
	phase string
	// receipt содержит поля квитанции, включая статус и причину отказа. Каноническое содержимое
	// запроса и его отпечаток не удерживаются.
	receipt CommandReceipt
	// streamID содержит известный идентификатор родительского потока.
	streamID ID
	// destinationID содержит назначение прочитанного снимка выхода, если он доступен.
	destinationID ID
	// writeErr сообщает о неподтверждённом исходе записи вместо перехода квитанции.
	writeErr error
}

// WithCommandLogger передаёт операциям управления общий журнал. Он выводит результаты записи
// квитанций после освобождения RuntimeAuthority. При logger == nil ctx сохраняется без изменений.
func WithCommandLogger(ctx context.Context, logger *slog.Logger) context.Context {
	if logger == nil {
		return ctx
	}
	// sink сохраняет уже выбранный журнал и возможные снимки внешнего участка.
	if sink, _ := ctx.Value(commandLogKey{}).(commandLogSink); sink.logger == logger {
		return ctx
	}
	return context.WithValue(ctx, commandLogKey{}, commandLogSink{logger: logger})
}

// DeferCommandLogs сохраняет записи из дочернего ctx до вызова возвращённой функции.
// Внешний владелец использует её после снятия блокировки или завершения связанных шагов,
// чтобы синхронный вывод не занял отведённый им срок. Вложенные вызовы передают снимки тому же
// владельцу. Добавление и вывод выполняются последовательно.
func DeferCommandLogs(ctx context.Context) (context.Context, func()) {
	// sink содержит журнал текущей операции и, если уже есть, внешний набор отложенных записей.
	sink, _ := ctx.Value(commandLogKey{}).(commandLogSink)
	if sink.logger == nil || sink.delayed != nil {
		return ctx, func() {
			// Вложенный вызов оставляет вывод внешнему владельцу. Без журнала работы нет.
		}
	}
	// entries принадлежат только этому синхронному участку и освобождаются при выводе.
	var entries []commandLogEntry
	sink.delayed = &entries
	return context.WithValue(ctx, commandLogKey{}, sink), func() {
		// Пишет снимки в порядке сохранения после выхода из связанного участка работы.
		// entry содержит очередной подтверждённый переход.
		for _, entry := range entries {
			entry.log(ctx, sink.logger)
		}
		entries = nil
	}
}

// commandWrite сохраняет переходы квитанций вместе с обычной записью fn. Повтор транзакции начинает
// новый набор снимков. Вывод возможен после успешного возврата Write, когда транзакция и общая
// блокировка RuntimeAuthority уже завершены.
func (s *Service) commandWrite(ctx context.Context, fn func(Repositories, *[]commandLogEntry) error) error {
	return writeCommandJournal(ctx, func(transaction func(Repositories) error) error {
		// Выполняет транзакцию через обычный Write с прежним контекстом.
		return s.uow.Write(ctx, transaction)
	}, fn)
}

// writeCommandJournal оборачивает обычную или защищённую владельцем запись write. fn накапливает
// снимки только для текущего вызова переданной транзакции.
func writeCommandJournal(ctx context.Context, write func(func(Repositories) error) error, fn func(Repositories, *[]commandLogEntry) error) error {
	// sink задаёт режим вывода и остаётся пустым для вызовов без подключённого журнала.
	sink, _ := ctx.Value(commandLogKey{}).(commandLogSink)
	if sink.logger == nil {
		return write(func(r Repositories) error {
			// Передаёт те же репозитории без сбора диагностических снимков.
			return fn(r, nil)
		})
	}
	// entries содержит только изменения последней попытки записи, без снимков прежнего rollback.
	var entries []commandLogEntry
	// err сообщает об исходе Write, включая возможный неподтверждённый результат COMMIT.
	err := write(func(r Repositories) error {
		// Сбрасывает снимки откатившейся попытки и выполняет запись с исходными репозиториями.
		entries = entries[:0]
		return fn(r, &entries)
	})
	if err != nil {
		return err
	}
	sink.publish(ctx, entries)
	return nil
}

// publish выводит entries сразу либо сохраняет их до того, как внешний владелец запустит вывод.
func (sink commandLogSink) publish(ctx context.Context, entries []commandLogEntry) {
	if sink.logger == nil {
		return
	}
	if sink.delayed != nil {
		*sink.delayed = append(*sink.delayed, entries...)
	} else {
		// entry содержит очередной переход квитанции после подтверждения транзакции.
		for _, entry := range entries {
			entry.log(ctx, sink.logger)
		}
	}
}

// recordCommandLog сохраняет только выбранные поля c, дополняя их уже прочитанными идентификаторами.
// o обозначает известный выход этой команды. Вывод происходит у владельца commandWrite.
func recordCommandLog(entries *[]commandLogEntry, phase string, c CommandReceipt, streamID ID, o *SessionOutput) {
	if entries == nil {
		return
	}
	c.Identity, c.Fingerprint = nil, ""
	// entry фиксирует состояние квитанции и выбранные идентификаторы на момент записи.
	entry := commandLogEntry{phase: phase, receipt: c, streamID: streamID}
	if o != nil && o.ID == c.OutputID {
		entry.destinationID = o.Snapshot.Destination.ID
	}
	if entry.streamID == "" && c.Kind == CommandStartSession {
		entry.streamID = c.TargetID
	}
	if c.FailureReason != nil {
		if entry.streamID == "" {
			entry.streamID = c.FailureReason.Context.StreamID
		}
		if entry.destinationID == "" {
			entry.destinationID = c.FailureReason.Context.DestinationID
		}
	}
	*entries = append(*entries, entry)
}

// LogCommandIssueCheck сохраняет для журнала current после того, как чтение квитанции
// в Manager подтвердило ISSUED именно для проверявшейся попытки. ctx сохраняет порядок
// подтверждения выдачи и последующих переходов в пределах общего участка.
func LogCommandIssueCheck(ctx context.Context, current CommandReceipt) {
	// sink определяет, где хранить снимок подтверждённой выдачи до физического вывода.
	sink, _ := ctx.Value(commandLogKey{}).(commandLogSink)
	if sink.logger == nil {
		return
	}
	// entries содержит состояние квитанции из существующего контрольного чтения.
	var entries []commandLogEntry
	recordCommandLog(&entries, "dispatch_check", current, "", nil)
	sink.publish(ctx, entries)
}

// LogCommandCompletionCheck сообщает итог существующей сверки неоднозначного Complete. current
// содержит подтверждённую терминальную квитанцию при err == nil. Иначе current обозначает
// проверявшуюся попытку, а err сохраняет причину отсутствия подтверждения.
func LogCommandCompletionCheck(ctx context.Context, current CommandReceipt, err error) {
	// sink выбирает немедленный или отложенный вывод с учётом внешней блокировки.
	sink, _ := ctx.Value(commandLogKey{}).(commandLogSink)
	if sink.logger == nil {
		return
	}
	// entries содержит один снимок исхода контрольного чтения квитанции.
	var entries []commandLogEntry
	recordCommandLog(&entries, "completion_check", current, "", nil)
	entries[0].writeErr = err
	sink.publish(ctx, entries)
}

// log пишет подтверждённый переход квитанции с известными идентификаторами. Команда,
// отозванная последующим управлением, отличается от потери владельца и ошибки исполнения.
func (entry commandLogEntry) log(ctx context.Context, logger *slog.Logger) {
	// c содержит подтверждённое состояние квитанции с причиной, если переход был неуспешным.
	c := entry.receipt
	// level и outcome определяют уровень и смысл наблюдаемого перехода.
	level, outcome := slog.LevelInfo, "succeeded"
	switch c.Status {
	case CommandIssued:
		level, outcome = slog.LevelDebug, "issued"
	case CommandFailed:
		level, outcome = slog.LevelWarn, "failed"
	case CommandInterrupted:
		level, outcome = slog.LevelWarn, "interrupted"
		if c.FailureReason != nil && c.FailureReason.Code == FailureCommandSuperseded {
			level, outcome = slog.LevelInfo, "canceled"
		}
	}
	if entry.writeErr != nil {
		level, outcome = slog.LevelWarn, "completion_unconfirmed"
	} else if entry.phase == "completion_check" {
		outcome = "completion_confirmed"
	} else if entry.phase == "dispatch_check" {
		outcome = "issued_confirmed"
	}
	if !logger.Enabled(ctx, level) {
		return
	}
	// attrs объединяет идентичность команды, стадию и подтверждённый статус.
	attrs := []slog.Attr{
		slog.String("component", "session"), slog.String("operation", string(c.Kind)),
		slog.String("phase", entry.phase), slog.String("outcome", outcome),
		slog.String("request_id", c.RequestID), slog.String("command_id", string(c.ID)),
		slog.String("session_id", string(c.SessionID)), slog.String("incarnation", c.Incarnation), slog.Uint64("lifecycle", c.Lifecycle),
	}
	if entry.writeErr == nil {
		attrs = append(attrs, slog.String("command_status", string(c.Status)))
	}
	if c.Attempt != 0 {
		attrs = append(attrs, slog.Uint64("attempt", c.Attempt))
	}
	if c.OutputID != "" {
		attrs = append(attrs, slog.String("output_id", string(c.OutputID)), slog.Uint64("output_generation", c.OutputGeneration))
	}
	if entry.streamID != "" {
		attrs = append(attrs, slog.String("stream_id", string(entry.streamID)))
	}
	if entry.destinationID != "" {
		attrs = append(attrs, slog.String("destination_id", string(entry.destinationID)))
	}
	if entry.writeErr != nil {
		// reason различает истечение срока, отмену и остальные ошибки проверки.
		reason := "confirmation_failed"
		switch {
		case errors.Is(entry.writeErr, context.DeadlineExceeded):
			reason = "deadline_exceeded"
		case errors.Is(entry.writeErr, context.Canceled):
			reason = "canceled"
		}
		attrs = append(attrs, slog.String("reason", reason), slog.Any("error", entry.writeErr))
	} else if c.Failure != "" {
		attrs = append(attrs, slog.String("error", c.Failure))
	}
	if entry.writeErr == nil && c.FailureReason != nil {
		attrs = append(attrs, slog.String("reason", string(c.FailureReason.Code)))
	}
	logger.LogAttrs(ctx, level, "session_command", attrs...)
}

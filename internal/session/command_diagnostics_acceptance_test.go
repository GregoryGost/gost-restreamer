package session

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/GregoryGost/gost-restreamer/internal/core"
	"github.com/GregoryGost/gost-restreamer/internal/monitoring/logging"
	"github.com/GregoryGost/gost-restreamer/internal/storage"
)

// commandLogWriter позволяет наблюдать момент передачи целой записи журналом внешнему получателю.
type commandLogWriter func([]byte) (int, error)

// Write передаёт одну JSON-строку p управляемому тестом получателю.
func (w commandLogWriter) Write(p []byte) (int, error) { return w(p) }

// TestSupersededCommandDiagnosticsReleaseRuntimeBeforeWrite проверяет прерывание принятого
// запуска последующим Stop и доступность SQLite/RuntimeAuthority при заблокированном JSON-выводе.
func TestSupersededCommandDiagnosticsReleaseRuntimeBeforeWrite(t *testing.T) {
	// f содержит настоящую временную SQLite, Service и менеджер с синтетическими портами.
	f := newManagerFixture(t, false, nil)
	// ctx ограничивает создание команды и все контрольные ожидания, cancel освобождает таймер.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	// err подтверждает остановку диспетчера до проверки ожидающей квитанции.
	if err := f.manager.Close(ctx); err != nil {
		t.Fatal(err)
	}
	// start подтверждает принятие запуска без внешнего исполнения после остановки диспетчера.
	start, err := f.service.StartSession(ctx, core.StartSessionRequest{RequestID: "superseded-start", StreamID: f.stream.ID})
	if err != nil {
		t.Fatal(err)
	}
	// written передаёт строку в тест в момент начала физического вывода.
	written := make(chan map[string]any, 1)
	// released разрешает уже начатой записи завершиться.
	released := make(chan struct{})
	// release освобождает барьер ровно один раз, включая аварийный выход.
	release := sync.OnceFunc(func() {
		// Разрешает завершение задержанного вызова Write.
		close(released)
	})
	// stopped передаёт возврат команды Stop после подтверждённой записи прерывания.
	stopped := make(chan error, 1)
	// sink использует настоящий обработчик. Его вывод останавливается на записи отменённой команды.
	sink, err := logging.New(logging.Config{Level: slog.LevelInfo}, commandLogWriter(func(p []byte) (int, error) {
		// Передаёт событие прерванной команды тесту и удерживает вывод до завершения контрольной транзакции.
		// record принимает событие, записанное после отмены запуска.
		var record map[string]any
		// err сообщает об отказе разбора JSON в обработчике вывода.
		if err := json.Unmarshal(p, &record); err != nil {
			return 0, err
		}
		if record["msg"] == "session_command" && record["command_id"] == string(start.ID) {
			select {
			case written <- record:
			default:
				return 0, io.ErrShortWrite
			}
			<-released
		}
		return len(p), nil
	}), io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		// Запрашивает узкую остановку, которая прерывает неисполненную квитанцию запуска.
		// err содержит результат транзакции принятия команды остановки.
		_, err := f.service.StopSession(core.WithCommandLogger(ctx, sink.Logger()), core.SessionCommand{RequestID: "superseding-stop", SessionID: start.SessionID})
		stopped <- err
		close(stopped)
	}()
	t.Cleanup(func() {
		// Освобождает заблокированный вывод и присоединяет вызов управления до закрытия общего журнала.
		release()
		// cleanup задаёт независимый срок, stop освобождает таймер ожидания.
		cleanup, stop := context.WithTimeout(context.Background(), 2*time.Second)
		defer stop()
		select {
		// err сообщает об отказе Stop, а ok показывает, остался ли результат для проверки после основного сценария.
		case err, ok := <-stopped:
			if ok && err != nil {
				t.Error(err)
			}
		case <-cleanup.Done():
			t.Error("команда остановки не завершилась после освобождения вывода")
		}
		// err сообщает о незавершённом или неуспешном закрытии журнала.
		if err := sink.Close(cleanup); err != nil {
			t.Error(err)
		}
	})
	select {
	// record подтверждает терминальный исход самой отменённой команды, сохраняя её идентичность.
	case record := <-written:
		if record["outcome"] != "canceled" || record["command_status"] != string(core.CommandInterrupted) ||
			record["reason"] != string(core.FailureCommandSuperseded) || record["request_id"] != start.RequestID ||
			record["session_id"] != string(start.SessionID) || record["stream_id"] != string(f.stream.ID) {
			t.Fatalf("отмена потеряла причину или принадлежность: %v", record)
		}
	case <-ctx.Done():
		t.Fatal("журнал не получил подтверждённую отмену")
	}
	// writeCtx ограничивает контрольный захват общей RuntimeAuthority, stopWrite освобождает таймер.
	writeCtx, stopWrite := context.WithTimeout(ctx, time.Second)
	defer stopWrite()
	// persisted содержит квитанцию, видимую независимой транзакции при занятом выводе.
	var persisted core.CommandReceipt
	err = f.store.Write(writeCtx, func(r core.Repositories) error {
		// Читает прерванную квитанцию из отдельной транзакции под штатной RuntimeAuthority.
		// err сообщает об отказе чтения интересующей команды.
		var err error
		persisted, err = r.Runtime.Receipt(writeCtx, start.RequestID)
		return err
	})
	if err != nil || persisted.Status != core.CommandInterrupted || persisted.ID != start.ID {
		t.Fatalf("занятый вывод задержал COMMIT или удерживает RuntimeAuthority: %+v %v", persisted, err)
	}
	release()
	select {
	// err подтверждает возврат Stop после фактического завершения вывода.
	case err := <-stopped:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal("остановка не вернулась после освобождения вывода")
	}
	select {
	// duplicate сообщает о повторной терминальной записи одной отмены.
	case duplicate := <-written:
		t.Fatalf("одна отмена записана повторно: %v", duplicate)
	default:
	}
}

// lostControlIssueReply подменяет успешный ответ записи только при выдаче возобновления.
type lostControlIssueReply struct {
	// Store выполняет настоящую транзакцию SQLite и освобождает RuntimeAuthority перед подменой ответа.
	*storage.Store
	// committed передаёт тесту точную квитанцию, которую записала успешная транзакция.
	committed chan core.CommandReceipt
}

// Write возвращает отмену после успешного COMMIT возобновления. Остальные записи
// сохраняют свой результат. Callback получает исходные репозитории с наблюдением ISSUED.
func (s lostControlIssueReply) Write(ctx context.Context, callback func(core.Repositories) error) error {
	// issued сохраняет квитанцию только из последнего вызова callback в настоящей транзакции.
	var issued core.CommandReceipt
	// err сообщает исход Store.Write перед возможной подменой подтверждения.
	err := s.Store.Write(ctx, func(r core.Repositories) error {
		// Подставляет наблюдение обновления квитанции и сбрасывает снимок прежней попытки.
		issued = core.CommandReceipt{}
		r.Runtime = observeResumeIssue{RuntimeRepository: r.Runtime, issued: &issued}
		return callback(r)
	})
	if err != nil || issued.ID == "" {
		return err
	}
	select {
	case s.committed <- issued:
	default:
	}
	return context.Canceled
}

// observeResumeIssue наблюдает запись ISSUED в текущей транзакции без подмены её результата.
type observeResumeIssue struct {
	// RuntimeRepository выполняет все операции репозитория в существующей транзакции.
	core.RuntimeRepository
	// issued принимает точную квитанцию до COMMIT, итог которого затем проверяет Write.
	issued *core.CommandReceipt
}

// UpdateReceipt сохраняет c с обычной проверкой revision и отмечает выданное возобновление.
func (r observeResumeIssue) UpdateReceipt(ctx context.Context, c core.CommandReceipt, revision uint64) error {
	// err сообщает отказ настоящего обновления и исключает снимок непрошедшего перехода.
	err := r.RuntimeRepository.UpdateReceipt(ctx, c, revision)
	if err == nil && c.Kind == core.CommandResumeSession && c.Status == core.CommandIssued {
		*r.issued = c
	}
	return err
}

// TestSessionControlAppliesBeforeIssuedDiagnosticWrite удерживает физический DEBUG
// после выдачи паузы и после подтверждения точной попытки возобновления отдельным
// чтением SQLite. Текущая ревизия реестра должна уже отражать управление.
func TestSessionControlAppliesBeforeIssuedDiagnosticWrite(t *testing.T) {
	// issuedWrite связывает вход в Write с разрешением открыть его после проверок.
	type issuedWrite struct {
		// record содержит точную выдачу, сериализованную обработчиком журнала.
		record map[string]any
		// release разрешает вывод конкретной записи.
		release chan struct{}
	}
	// written передаёт начало вывода очередной проверяемой записи.
	written := make(chan issuedWrite, 1)
	// released прекращает все ожидания записи при выходе из теста.
	released := make(chan struct{})
	// sink направляет события менеджера в управляемый получатель, err сообщает об отказе создания.
	sink, err := logging.New(logging.Config{Level: slog.LevelDebug}, commandLogWriter(func(p []byte) (int, error) {
		// Удерживает выдачу управляющих команд и пропускает остальные строки журнала.
		// record содержит отдельное событие журнала до завершения записи.
		var record map[string]any
		// err сообщает об ошибке разбора JSON.
		if err := json.Unmarshal(p, &record); err != nil {
			return 0, err
		}
		if record["msg"] == "session_command" && record["command_status"] == string(core.CommandIssued) &&
			(record["operation"] == string(core.CommandPauseSession) || record["operation"] == string(core.CommandResumeSession)) {
			// write сообщает о входе в физический вывод и ожидает разрешения для этой записи.
			write := issuedWrite{record: record, release: make(chan struct{})}
			select {
			case written <- write:
			case <-released:
				return len(p), nil
			}
			select {
			case <-write.release:
			case <-released:
			}
		}
		return len(p), nil
	}), io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		// Закрывает журнал в отдельном сроке после остановки менеджера.
		// ctx ограничивает ожидание закрытия, cancel освобождает таймер.
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		// err сообщает о незавершённом выводе или ошибке получателя.
		if err := sink.Close(ctx); err != nil {
			t.Error(err)
		}
	})
	// f содержит настоящую временную SQLite и сессию без запуска исходящих назначений.
	f := newManagerFixture(t, false, func(c *Config) {
		// Отправляет события обеих команд в управляемый журнал.
		c.Logger = sink.Logger()
	})
	// committed подтверждает выполненный COMMIT возобновления перед потерей ответа.
	committed := make(chan core.CommandReceipt, 1)
	f = replaceAdmissionManager(t, f, lostControlIssueReply{Store: f.store, committed: committed})
	t.Cleanup(func() {
		// Освобождает задержанный вывод прежде, чем очистка начнёт закрывать менеджер.
		close(released)
	})
	// parent обозначает точное готовое выполнение с живым реестром групп.
	parent := startAdmissionParent(t, f)
	// ctx ограничивает приём, физический вывод и контрольные чтения, cancel освобождает таймер.
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	// scenario связывает приём команды с фактическим состоянием реестра и видом доказательства выдачи.
	for _, scenario := range []struct {
		// kind отличает паузу с обычным COMMIT от возобновления с потерянным подтверждением.
		kind core.CommandKind
		// call отправляет управляющую команду через реального диспетчера.
		call func(context.Context, core.SessionCommand) (core.CommandReceipt, error)
		// paused содержит ожидаемое состояние после применения этой команды.
		paused bool
		// phase и outcome отличают прямое подтверждение COMMIT от подтверждения отдельным чтением.
		phase, outcome string
	}{
		{core.CommandPauseSession, f.manager.PauseSession, true, "dispatch", "issued"},
		{core.CommandResumeSession, f.manager.ResumeSession, false, "dispatch_check", "issued_confirmed"},
	} {
		// accepted содержит принятую квитанцию, err сообщает отказ допуска.
		accepted, err := scenario.call(ctx, core.SessionCommand{RequestID: string(scenario.kind), SessionID: parent.SessionID})
		if err != nil {
			t.Fatal(err)
		}
		// write сохраняет текущую заблокированную запись до завершения контрольных чтений.
		var write issuedWrite
		select {
		case write = <-written:
		case <-ctx.Done():
			t.Fatalf("выдача %s не попала в журнал", scenario.kind)
		}
		// persisted содержит фактическую квитанцию из отдельного чтения штатного Store.
		persisted, err := f.service.GetReceipt(ctx, accepted.ID)
		if err != nil {
			t.Fatal(err)
		}
		if persisted.Attempt != 1 || write.record["phase"] != scenario.phase || write.record["outcome"] != scenario.outcome ||
			write.record["level"] != "DEBUG" || write.record["command_id"] != string(persisted.ID) ||
			write.record["request_id"] != accepted.RequestID || write.record["session_id"] != string(parent.SessionID) ||
			write.record["incarnation"] != parent.Incarnation || write.record["lifecycle"] != float64(parent.Lifecycle) ||
			write.record["attempt"] != float64(persisted.Attempt) {
			t.Fatalf("выдача %s не соответствует сохранённой попытке: %v", scenario.kind, write.record)
		}
		if scenario.kind == core.CommandResumeSession {
			select {
			// issued содержит COMMIT, который обёртка скрыла за ошибкой после возврата Store.Write.
			case issued := <-committed:
				if issued.ID != persisted.ID || issued.Attempt != persisted.Attempt || issued.SessionID != persisted.SessionID ||
					issued.Incarnation != persisted.Incarnation || issued.Lifecycle != persisted.Lifecycle {
					t.Fatal("повторная сверка заменила выданную попытку")
				}
			default:
				t.Fatal("нет подтверждения инъекции ошибки после COMMIT")
			}
		}
		// current содержит желаемое управление и ревизию, которую должен получить реестр.
		current, err := f.service.GetSession(ctx, parent.SessionID)
		if err != nil || current.DesiredPaused != scenario.paused {
			t.Fatalf("не сохранено управление %s: %v %v", scenario.kind, current.DesiredPaused, err)
		}
		f.manager.mu.Lock()
		// node содержит локальное выполнение той же родительской Session.
		node := f.manager.sessions[parent.SessionID]
		f.manager.mu.Unlock()
		if node == nil {
			t.Fatal("диспетчер потерял готовое выполнение")
		}
		node.mu.Lock()
		// registry принимает управление по монотонной ревизии и отклоняет противоречие для той же ревизии.
		registry := node.registry
		node.mu.Unlock()
		if registry == nil || !errors.Is(registry.ApplyControl(current.Revision, !scenario.paused), core.ErrConflict) {
			t.Fatalf("вывод ISSUED задержал применение управления %s", scenario.kind)
		}
		close(write.release)
		// done содержит финальную квитанцию той же попытки после освобождения вывода.
		if done := waitReceipt(t, f, accepted); done.Status != core.CommandSucceeded || done.Attempt != persisted.Attempt {
			t.Fatalf("контроль завершился другой попыткой или отказом: %+v", done)
		}
	}
}

// reconcilePreparationProbe сообщает тесту, с каким состоянием контекста Manager доходит
// до сверки подготовки в единственном явно запущенном проходе.
type reconcilePreparationProbe struct {
	// lifecycleOwner обслуживает закрытие допуска и завершение фикстуры подготовки.
	lifecycleOwner
	// entered получает ошибку контекста на входе в сверку, включая nil для действующего срока.
	entered chan error
}

// Reconcile отмечает состояние ctx при входе и возвращает успех. Повторный вход при занятом
// канале наблюдения не задерживает проход.
func (p *reconcilePreparationProbe) Reconcile(ctx context.Context) error {
	select {
	case p.entered <- ctx.Err():
	default:
	}
	return nil
}

// TestReconcileCompletesCleanupPageBeforeDiagnosticWrite удерживает первый INFO об очистке
// на выходе JSON-обработчика. Пока запись заблокирована, оба намерения и обе квитанции уже
// подтверждены в SQLite, а сверка подготовки получила действующий контекст того же прохода.
func TestReconcileCompletesCleanupPageBeforeDiagnosticWrite(t *testing.T) {
	// f содержит настоящую временную SQLite, first обозначает выданный первый выход,
	// manager позволяет выполнить один проход без фонового диспетчера.
	f, first, _, manager := outputReasonAttempt(t, true, false)
	// ctx ограничивает операции теста, cancel освобождает его таймер.
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	// destination добавляет второе назначение той же группы, err сообщает об отказе настройки.
	destination, err := f.service.CreateDestination(ctx, core.Destination{
		StreamID: f.stream.ID, GroupID: f.destination.GroupID, Name: "Второй выход",
		Platform: f.destination.Platform, Endpoint: f.destination.Endpoint,
	})
	if err != nil {
		t.Fatal(err)
	}
	// second содержит принятый второй выход. Предварительные ресурсы выданной Session
	// требуют подтверждения даже без отдельного запуска этого выхода.
	second, err := f.service.AddOutput(ctx, core.AddOutputRequest{
		RequestID: "reconcile-add-second", SessionID: first.SessionID, DestinationID: destination.ID, Binding: f.binding,
	})
	if err != nil {
		t.Fatal(err)
	}
	// stops связывает каждый выход с точной выданной попыткой StopOutput.
	stops := make(map[core.ID]core.ExecutionFence, 2)
	// output содержит принятый запуск очередного выхода, который будет остановлен.
	for _, output := range []core.CommandReceipt{first, second} {
		// stop содержит принятую остановку, err сообщает об отказе её принятия.
		stop, err := f.service.StopOutput(ctx, core.OutputCommand{
			RequestID: "reconcile-stop-" + output.RequestID, OutputID: output.OutputID,
		})
		if err != nil || stop.Status != core.CommandPending {
			t.Fatalf("остановка %s не ждёт очистки: %s (%v)", output.OutputID, stop.Status, err)
		}
		// fence удостоверяет конкретную попытку StopOutput. Выданные квитанции не создают
		// дополнительных работников при запуске проверяемого прохода.
		fence, err := f.service.Claim(ctx, stop.RequestID)
		if err != nil {
			t.Fatal(err)
		}
		if err = f.service.MarkIssued(ctx, fence); err != nil {
			t.Fatal(err)
		}
		stops[output.OutputID] = fence
	}
	// page сохраняет оба неподтверждённых намерения в порядке их чтения диспетчером.
	page, err := f.service.ListCleanups(ctx, core.PageRequest{Query: core.ListQuery{Limit: manager.config.PageSize, PendingOnly: true}})
	if err != nil || len(page.Items) != 2 || page.NextCursor != "" {
		t.Fatalf("в проходе нужны две очистки на одной странице: %+v (%v)", page, err)
	}
	// firstStop задаёт команду первого намерения, вывод которой удерживает тест.
	firstStop := stops[page.Items[0].OutputID]
	// written передаёт разобранные записи обеих подтверждённых очисток.
	written := make(chan map[string]any, 2)
	// released разрешает первому вызову Write закончиться, done означает возврат всего прохода.
	released, done := make(chan struct{}), make(chan struct{})
	// release освобождает удерживаемую запись при успехе и при аварийном завершении теста.
	release := sync.OnceFunc(func() {
		// Открывает общий барьер для уже начатой записи.
		close(released)
	})
	// sink предоставляет настоящий JSON-обработчик с задержкой вывода первой очистки.
	sink, err := logging.New(logging.Config{Level: slog.LevelInfo}, commandLogWriter(func(p []byte) (int, error) {
		// Принимает JSON-строку p и задерживает вывод первого подтверждения очистки.
		// record содержит поля одного события в начале записи.
		var record map[string]any
		// err сообщает об ошибке разбора строки обработчика.
		if err := json.Unmarshal(p, &record); err != nil {
			return 0, err
		}
		if record["msg"] == "session_command" && record["phase"] == "cleanup_confirmed" {
			select {
			case written <- record:
			default:
				return 0, io.ErrShortWrite
			}
			if record["command_id"] == string(firstStop.CommandID) {
				<-released
			}
		}
		return len(p), nil
	}), io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	// preparation наблюдает вход в следующий шаг сверки, пока двигается тот же проход.
	preparation := &reconcilePreparationProbe{entered: make(chan error, 1)}
	manager.config.Logger, manager.config.Preparation = sink.Logger(), preparation
	manager.ctx = core.WithCommandLogger(ctx, sink.Logger())
	// У локального владельца нет оставшихся работников выходов. Идентификаторы ограничивают
	// подтверждение именно его Session и её прежних попыток, сохранённых в SQLite.
	manager.sessions[first.SessionID] = &sessionNode{running: true, fence: core.ExecutionFence{
		SessionID: first.SessionID, Incarnation: first.Incarnation, Lifecycle: first.Lifecycle,
	}}
	go func() {
		// Выполняет один проход без повторного запуска после задержанного вывода.
		defer close(done)
		manager.reconcile()
	}()
	t.Cleanup(func() {
		// Освобождает Write и дожидается возврата прохода до закрытия его общих зависимостей.
		release()
		// cleanup задаёт независимый срок остановки, stop освобождает его таймер.
		cleanup, stop := context.WithTimeout(context.Background(), 2*time.Second)
		defer stop()
		select {
		case <-done:
		case <-cleanup.Done():
			t.Error("проход остался занят после освобождения вывода")
		}
		// err сообщает об отказе закрытия журнала, включая ошибки JSON-получателя.
		if err := sink.Close(cleanup); err != nil {
			t.Error(err)
		}
	})

	// firstRecord удерживает первое подтверждение для проверки его полей после возврата прохода.
	var firstRecord map[string]any
	select {
	case firstRecord = <-written:
		if firstRecord["command_id"] != string(firstStop.CommandID) {
			t.Fatalf("вывод начался с другой команды: %v", firstRecord)
		}
	case <-ctx.Done():
		t.Fatal("первая очистка не попала в журнал")
	}
	// intent обозначает исходную точную очистку, пока первый Write всё ещё заблокирован.
	for _, intent := range page.Items {
		// fence связывает намерение с выданной остановкой того же выхода.
		fence := stops[intent.OutputID]
		// current и err показывают долговечное состояние намерения в отдельном чтении SQLite.
		current, err := f.service.GetCleanup(ctx, intent.ID)
		if err != nil || !current.Acknowledged || core.CleanupFenceFor(current) != core.CleanupFenceFor(intent) {
			t.Fatalf("при занятом выводе очистка %s не подтверждена: %+v (%v)", intent.ID, current, err)
		}
		// receipt содержит результат именно выданной попытки остановки.
		receipt, err := f.service.GetReceipt(ctx, fence.CommandID)
		if err != nil || receipt.Status != core.CommandSucceeded || receiptFence(receipt) != fence {
			t.Fatalf("при занятом выводе остановка %s не завершена: %+v (%v)", fence.CommandID, receipt, err)
		}
	}
	select {
	// err содержит состояние общего срока в момент входа в сверку подготовки.
	case err := <-preparation.entered:
		if err != nil {
			t.Fatalf("срок прохода истёк до сверки подготовки: %v", err)
		}
	default:
		t.Fatal("вывод начался до сверки подготовки")
	}
	release()
	waitStopLoggingSignal(t, ctx, done)
	if len(written) != 1 {
		t.Fatalf("после освобождения вывода получено %d записей очистки вместо одной", len(written))
	}
	// record содержит очередное подтверждение из фактического JSON-вывода.
	for _, record := range []map[string]any{firstRecord, <-written} {
		// outputID называет подтверждённый выход, ok показывает наличие его идентификатора в JSON.
		outputID, ok := record["output_id"].(string)
		// fence определяет выданную попытку сравниваемой остановки, expected исключает дубликаты.
		fence, expected := stops[core.ID(outputID)]
		if !ok || !expected || record["command_id"] != string(fence.CommandID) ||
			record["command_status"] != string(core.CommandSucceeded) || record["level"] != "INFO" ||
			record["session_id"] != string(first.SessionID) || record["attempt"] != float64(fence.Attempt) ||
			record["output_generation"] != float64(fence.OutputGeneration) {
			t.Fatalf("запись очистки не соответствует выданной остановке: %v", record)
		}
		delete(stops, core.ID(outputID))
	}
}

package session

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/GregoryGost/gost-restreamer/internal/core"
	"github.com/GregoryGost/gost-restreamer/internal/monitoring/logging"
)

// sessionStopRecord хранит поля JSON, по которым оператор различает завершение и отказ очистки.
type sessionStopRecord struct {
	// Event содержит имя события приложения.
	Event string `json:"msg"`
	// Level содержит уровень события.
	Level string `json:"level"`
	// Operation указывает действие менеджера в записи об ошибке.
	Operation string `json:"operation"`
	// Reason содержит машинно-читаемое объяснение результата.
	Reason string `json:"reason"`
	// StreamID связывает результат с потоком.
	StreamID core.ID `json:"stream_id"`
	// SessionID связывает результат с конкретным запуском потока.
	SessionID core.ID `json:"session_id"`
}

// sessionStopLog получает сериализованные записи обработчика и отмечает интересующие события до
// возврата Write. Каналы сохраняют последовательность событий каждого выходного потока.
type sessionStopLog chan sessionStopRecord

// Write передаёт распознанные события остановки в очередь out. Возвращает ошибку для невалидного
// JSON или переполнения очереди, чтобы эти случаи были видны при закрытии журнала.
func (out sessionStopLog) Write(p []byte) (int, error) {
	// record содержит разобранные поля одной записи приложения.
	var record sessionStopRecord
	// err сообщает об отказе разбора JSON, сформированного обработчиком.
	if err := json.Unmarshal(p, &record); err != nil {
		return 0, err
	}
	if record.Event == "session_stopped" || record.Event == "session_operation" && record.Operation == "parent_cleanup" {
		select {
		case out <- record:
		default:
			return 0, io.ErrShortWrite
		}
	}
	return len(p), nil
}

// TestStopLoggingRequiresPhysicalCleanup останавливает запущенную Session через Manager, удерживая
// работающий сборщик метрик. Проверяет отсутствие преждевременного подтверждения, ошибку истёкшей
// очистки и единственное подтверждение при штатном завершении.
func TestStopLoggingRequiresPhysicalCleanup(t *testing.T) {
	// failCleanup выбирает, удерживать ли сборщик до истечения срока очистки.
	for _, failCleanup := range []bool{false, true} {
		t.Run(map[bool]string{false: "confirmed", true: "cleanup_failed"}[failCleanup], func(t *testing.T) {
			// Каждый подтест создаёт отдельную работающую Session и управляет освобождением её сборщика.

			// stdout принимает подтверждения, stderr принимает сообщения об ошибках.
			stdout, stderr := make(sessionStopLog, 16), make(sessionStopLog, 16)
			// sink предоставляет действующий JSON-обработчик, err сообщает об отказах сценария.
			sink, err := logging.New(logging.Config{Level: slog.LevelInfo}, stdout, stderr)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				// Закрывает журнал после остановки Manager и проверяет ошибки JSON-записи.
				// err содержит ошибку журналирования или закрытия.
				if err := sink.Close(context.Background()); err != nil {
					t.Error(err)
				}
			})
			// f содержит менеджер и синтетический поток без исходящих назначений.
			f := newManagerFixture(t, false, func(c *Config) {
				// Направляет журнал c в проверяемый обработчик. Для случая отказа сокращает
				// только ожидание сборщика, оставляя конечный срок остальной очистки.
				c.Logger = sink.Logger()
				if failCleanup {
					c.Monitoring.ShutdownTimeout = 100 * time.Millisecond
				}
			})
			// ctx ограничивает ожидания сценария, cancel освобождает его таймер.
			ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
			defer cancel()
			// start содержит квитанцию запуска проверяемой Session.
			start, err := f.manager.StartSession(ctx, core.StartSessionRequest{RequestID: "logging-start", StreamID: f.stream.ID})
			if err != nil {
				t.Fatal(err)
			}
			// receipt подтверждает успешный запуск перед установкой барьера очистки.
			if receipt := waitReceipt(t, f, start); receipt.Status != core.CommandSucceeded {
				t.Fatal(receipt)
			}
			f.manager.mu.Lock()
			// node предоставляет сборщик и сигнал выхода конкретного локального исполнения.
			node := f.manager.sessions[start.SessionID]
			f.manager.mu.Unlock()
			if node == nil || node.sampler == nil {
				t.Fatal("у запущенной Session отсутствует сборщик")
			}
			// entered сообщает о начале чтения; release разрешает завершение, в том числе при очистке.
			entered, release := make(chan struct{}), make(chan struct{})
			// finish освобождает сборщик однократно при штатном ходе теста или досрочном выходе.
			finish := sync.OnceFunc(func() {
				// Разрешает сборщику завершить чтение. Явное освобождение и defer используют один вызов.
				close(release)
			})
			defer finish()
			if err = node.sampler.Register(1<<63, func(context.Context, time.Time, bool) error {
				// Имитирует уже начавшееся чтение, которое физически завершится после release.
				close(entered)
				<-release
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			waitStopLoggingSignal(t, ctx, entered)
			// request идентифицирует Stop для повторного вызова с тем же RequestID.
			request := core.SessionCommand{RequestID: "logging-stop", SessionID: start.SessionID}
			// accepted содержит принятую квитанцию Stop до разблокирования сборщика.
			accepted, err := f.manager.StopSession(ctx, request)
			if err != nil || accepted.ID == "" {
				t.Fatalf("остановка не принята: %+v %v", accepted, err)
			}
			waitStopLoggingSignal(t, ctx, node.ctx.Done())
			if !failCleanup {
				// receipt подтверждает выполнение управляющей команды, пока физическая очистка ждёт сборщик.
				if receipt := waitReceipt(t, f, accepted); receipt.Status != core.CommandSucceeded {
					t.Fatal(receipt)
				}
			}
			select {
			// premature содержит неожиданное подтверждение до освобождения ресурса.
			case premature := <-stdout:
				t.Fatalf("при незавершённом сборщике получена запись %+v", premature)
			default:
			}
			if failCleanup {
				// failure содержит ошибку очистки, возникшую до освобождения сборщика.
				failure := waitSessionStopRecord(t, ctx, stderr)
				if failure.Event != "session_operation" || failure.Level != "ERROR" || failure.Operation != "parent_cleanup" || failure.Reason != "cleanup_failed" || failure.StreamID != f.stream.ID || failure.SessionID != start.SessionID {
					t.Fatalf("неверный результат отказа очистки: %+v", failure)
				}
				waitStopLoggingSignal(t, ctx, node.done)
				select {
				// premature содержит ложное подтверждение после ошибки, пока ресурс всё ещё удерживается.
				case premature := <-stdout:
					t.Fatalf("после отказа очистки получено подтверждение %+v", premature)
				default:
				}
				finish()
				waitStopLoggingSignal(t, ctx, node.sampler.Done())
				return
			}
			finish()
			waitStopLoggingSignal(t, ctx, node.done)
			// stopped содержит запись успешного физического завершения.
			stopped := waitSessionStopRecord(t, ctx, stdout)
			if stopped.Event != "session_stopped" || stopped.Level != "INFO" || stopped.Reason != "stop_confirmed" || stopped.StreamID != f.stream.ID || stopped.SessionID != start.SessionID {
				t.Fatalf("неверное подтверждение физического завершения: %+v", stopped)
			}
			// prior содержит повторно возвращённую квитанцию той же команды Stop.
			prior, err := f.manager.StopSession(ctx, request)
			if err != nil || prior.ID != accepted.ID {
				t.Fatalf("повтор Stop не вернул исходную квитанцию: %+v %v", prior, err)
			}
			if err = f.manager.Close(ctx); err != nil {
				t.Fatal(err)
			}
			if len(stdout)+len(stderr) != 0 {
				t.Fatalf("лишние записи остановки после завершения: stdout=%d stderr=%d", len(stdout), len(stderr))
			}
		})
	}
}

// TestStopLoggingExcludesOwnerLoss отзывает владельца работающей Session без вызова StopSession.
// Проверяет, что физическое завершение после компенсации не записывается как штатный Stop.
func TestStopLoggingExcludesOwnerLoss(t *testing.T) {
	// stdout принимает записи остановки из обычного потока вывода.
	stdout := make(sessionStopLog, 16)
	// sink предоставляет действующий обработчик. err сообщает об отказах сценария.
	sink, err := logging.New(logging.Config{Level: slog.LevelInfo}, stdout, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		// Закрывает журнал после остановки менеджера и проверяет ошибки JSON-записи.
		// err сообщает об отказе закрытия журнала.
		if err := sink.Close(context.Background()); err != nil {
			t.Error(err)
		}
	})
	// f содержит менеджер и синтетический поток без исходящих назначений.
	f := newManagerFixture(t, false, func(c *Config) {
		// Направляет журнал менеджера в проверяемый обработчик.
		c.Logger = sink.Logger()
	})
	// ctx ограничивает отзыв и ожидание очистки, cancel освобождает таймер.
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	// start содержит квитанцию запуска до отзыва доступа к исполнению.
	start, err := f.manager.StartSession(ctx, core.StartSessionRequest{RequestID: "logging-owner-loss", StreamID: f.stream.ID})
	if err != nil {
		t.Fatal(err)
	}
	// receipt подтверждает успешный запуск проверяемой Session.
	if receipt := waitReceipt(t, f, start); receipt.Status != core.CommandSucceeded {
		t.Fatal(receipt)
	}
	f.manager.mu.Lock()
	// node предоставляет владельца и сигнал выхода проверяемого локального исполнения.
	node := f.manager.sessions[start.SessionID]
	f.manager.mu.Unlock()
	if node == nil {
		t.Fatal("проверяемая Session отсутствует")
	}
	node.mu.Lock()
	// owner содержит точный допуск, потерю которого моделирует тест.
	owner := node.owner
	node.mu.Unlock()
	if err = owner.Revoke(ctx); err != nil {
		t.Fatal(err)
	}
	waitStopLoggingSignal(t, ctx, node.done)
	waitRetirementCondition(t, ctx, func() bool {
		// Дожидается долговечного STOPPED после компенсации исполнения.
		// session содержит сохранённое состояние, err сообщает об отказе чтения.
		session, err := f.service.GetSession(ctx, start.SessionID)
		return err == nil && session.State == core.SessionStopped
	})
	if err = f.manager.Close(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	// falseConfirmation содержит ошибочно записанное подтверждение после внутренней компенсации.
	case falseConfirmation := <-stdout:
		t.Fatalf("компенсация записана как штатный Stop: %+v", falseConfirmation)
	default:
	}
}

// waitStopLoggingSignal ждёт signal о завершении проверяемой операции в пределах ctx, а при
// истечении срока завершает тест t.
func waitStopLoggingSignal(t *testing.T, ctx context.Context, signal <-chan struct{}) {
	t.Helper()
	select {
	case <-signal:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
}

// waitSessionStopRecord ждёт одну JSON-запись из stream в пределах ctx, а при истечении срока
// завершает тест t.
func waitSessionStopRecord(t *testing.T, ctx context.Context, stream sessionStopLog) sessionStopRecord {
	t.Helper()
	select {
	// record содержит первое полученное событие выбранного потока журнала.
	case record := <-stream:
		return record
	case <-ctx.Done():
		t.Fatal(ctx.Err())
		return sessionStopRecord{}
	}
}

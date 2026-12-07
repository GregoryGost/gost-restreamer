package app

import (
	"context"
	"errors"
	"io"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/GregoryGost/gost-restreamer/internal/config"
	"github.com/GregoryGost/gost-restreamer/internal/monitoring/logging"
)

// blockedLifecycleLog задерживает первую запись выбранного события и сохраняет все полные строки.
type blockedLifecycleLog struct {
	// output хранит строки, которые удалось передать получателю.
	output acceptanceLog
	// event задаёт имя события, удерживаемого до разрешения теста.
	event string
	// entered закрывается при входе в первую запись выбранного события.
	entered chan struct{}
	// release разрешает завершить заблокированную запись.
	release chan struct{}
	// first удерживает только первую запись события, чтобы тест мог заметить повтор.
	first sync.Once
}

// Write задерживает первую подходящую строку p, а после освобождения записывает её целиком.
func (w *blockedLifecycleLog) Write(p []byte) (int, error) {
	if strings.Contains(string(p), `"msg":"`+w.event+`"`) {
		w.first.Do(func() {
			// Сообщает тесту о начале физической записи и ждёт разрешения завершить её.
			close(w.entered)
			<-w.release
		})
	}
	return w.output.Write(p)
}

// TestShutdownStopsOwnersWhileFailureLogIsBlocked проверяет независимую остановку пользователей,
// сохранение журнала до конца записи и отсутствие повторной записи при поздней остановке.
func TestShutdownStopsOwnersWhileFailureLogIsBlocked(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// В виртуальном времени проверяет истечение первого срока без освобождения получателя.

		// output удерживает ERROR причины остановки до проверки результата первой попытки.
		output := &blockedLifecycleLog{event: "application_error", entered: make(chan struct{}), release: make(chan struct{})}
		// unblock разрешает запись и защищает освобождение при досрочном выходе теста.
		unblock := sync.OnceFunc(func() {
			// Освобождает заблокированный вывод при первом вызове unblock.
			close(output.release)
		})
		defer unblock()
		// sink пишет диагностику в управляемый stderr, а err сообщает об отказе его создания.
		sink, err := logging.New(logging.Config{}, io.Discard, output)
		if err != nil {
			t.Fatal(err)
		}
		// a моделирует приложение с независимым владельцем API и реальным журналом.
		a := &Application{sink: sink, gate: make(chan struct{}, 1), done: make(chan struct{})}
		a.gate <- struct{}{}
		// apiStopped закрывается при получении запроса остановки API.
		apiStopped := make(chan struct{})
		a.owners.api = sharedOwner("api", func(context.Context) error {
			// Фиксирует независимый запрос остановки, пока получатель журнала удерживает запись.
			close(apiStopped)
			return nil
		})
		a.owners.logger = newStopOwner("logger", sink.Close)
		// failure идентифицирует исходную ошибку, которую требуется записать один раз.
		failure := errors.New("контролируемый отказ обслуживания")
		// ctx ограничивает первую попытку виртуальной секундой, cancel освобождает её таймер.
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		// result позволяет проверить возврат первой попытки, пока запись ещё задержана.
		result := make(chan error, 1)
		go func() {
			// Начинает остановку с причиной и возвращает итог независимо от проверок теста.
			result <- a.ShutdownWithError(ctx, failure)
		}()
		select {
		case <-output.entered:
		case <-ctx.Done():
			t.Fatal("первая запись причины остановки не началась")
		}
		select {
		// err содержит итог остановки до разблокирования записи.
		case err := <-result:
			if !errors.Is(err, ErrPending) || !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("зависшая запись не удержала журнал: %v", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("остановка ждала синхронный вывод дольше своего срока")
		}
		if !isClosed(apiStopped) || isClosed(sink.Done()) || isClosed(a.Done()) {
			t.Fatal("зависшая запись нарушила запрос остановки API или освобождение журнала")
		}
		unblock()
		// retry задаёт новый срок для присоединения записи, stop освобождает таймер.
		retry, stop := context.WithTimeout(t.Context(), time.Second)
		defer stop()
		if err = a.ShutdownWithError(retry, failure); err != nil || !isClosed(sink.Done()) || !isClosed(a.Done()) {
			t.Fatalf("поздняя остановка не присоединила запись: %v", err)
		}
		if strings.Count(output.output.text(), failure.Error()) != 1 {
			t.Fatal("причина остановки потеряна или записана повторно")
		}
	})
}

// TestStartupLogStallPreservesCleanup проверяет возврат частичного приложения при отмене во время
// обязательного WARN или отчёта о запущенных слушателях и позднее присоединение записи.
func TestStartupLogStallPreservesCleanup(t *testing.T) {
	// helper содержит временный бинарник, необходимый для полной сборки приложения.
	helper := acceptanceHelper(t)
	// event задаёт запись, заблокированную до привязки слушателей или после запуска Serve.
	for _, event := range []string{"config_file_priority", "application_started"} {
		t.Run(event, func(t *testing.T) {
			// Отменяет запуск на выбранной записи и получает частичного владельца для повторной остановки.

			// c задаёт изолированное приложение и конечный срок ожидания частичной очистки.
			c := acceptanceConfig(t, helper)
			c.Lifecycle.ShutdownTimeout = time.Second
			// output задерживает только выбранную стартовую запись на stdout.
			output := &blockedLifecycleLog{event: event, entered: make(chan struct{}), release: make(chan struct{})}
			// unblock безопасно освобождает запись при проверке и последующей очистке.
			unblock := sync.OnceFunc(func() {
				// Снимает блокировку тестового stdout до остановки частичного приложения.
				close(output.release)
			})
			// stderr хранит причину отказа запуска в отдельном потоке.
			stderr := &acceptanceLog{}
			// d оставляет настоящие локальные слушатели и передаёт обоим потокам тестовые получатели.
			d := acceptanceDependencies(stderr)
			d.logger = func(c logging.Config) (*logging.Sink, error) {
				// Направляет выбранный WARN или INFO и причину остановки в раздельные получатели.
				return logging.New(c, output, stderr)
			}
			if event == "config_file_priority" {
				d.warning = &config.Warning{YAMLPath: "config.yaml", YMLPath: "config.yml", Selected: "config.yaml"}
			}
			// ctx отменяет запуск после входа в выбранную запись; cancel повторно вызывается при очистке.
			ctx, cancel := context.WithCancel(t.Context())
			// startupResult передаёт тесту частичного владельца и ошибку завершившегося запуска.
			type startupResult struct {
				// app остаётся владельцем незавершённых операций вывода.
				app *Application
				// err содержит ошибку запуска и результат частичной очистки.
				err error
			}
			// result переносит один результат запуска из управляющей горутины в тест.
			result := make(chan *startupResult, 1)
			// current сохраняет полученного владельца для проверки и очистки.
			var current *startupResult
			t.Cleanup(func() {
				// Освобождает вывод, получает частичного владельца при раннем отказе теста и останавливает его.
				cancel()
				unblock()
				if current == nil {
					select {
					case current = <-result:
					case <-time.After(5 * time.Second):
						t.Error("горутина запуска не завершилась после очистки")
					}
				}
				if current != nil && current.app != nil {
					acceptanceStop(t, current.app)
				}
			})
			go func() {
				// Сохраняет результат запуска, чтобы тест мог отменить его во время вывода.
				// a содержит владельца приобретённых ресурсов; err содержит исход запуска и очистки.
				a, err := start(ctx, c, d)
				result <- &startupResult{app: a, err: err}
			}()
			select {
			case <-output.entered:
			case current = <-result:
				t.Fatalf("запуск завершился до выбранной записи: %v", current.err)
			case <-time.After(5 * time.Second):
				t.Fatal("запуск не дошёл до выбранной записи")
			}
			cancel()
			select {
			case current = <-result:
			case <-time.After(5 * time.Second):
				t.Fatal("отмена не вернула частичного владельца при зависшем stdout")
			}
			if current.app == nil || !errors.Is(current.err, context.Canceled) || !errors.Is(current.err, ErrPending) {
				t.Fatalf("запуск потерял причину отмены или незавершённого владельца: %v", current.err)
			}
			if isClosed(current.app.sink.Done()) || isClosed(current.app.Done()) {
				t.Fatal("журнал закрыт до завершения стартовой записи")
			}
			if event == "config_file_priority" {
				if current.app.HTTPAddress() != "" || current.app.IngestAddress() != "" {
					t.Fatal("слушатели привязаны до завершения обязательного предупреждения")
				}
			} else if !isClosed(current.app.httpServe.done) || !isClosed(current.app.ingestServe.done) {
				t.Fatal("отмена запуска не остановила переданные транспортам слушатели")
			}
			unblock()
			acceptanceStop(t, current.app)
			if strings.Count(output.output.text(), event) != 1 || strings.Count(stderr.text(), "application_error") != 1 {
				t.Fatal("стартовая запись или причина очистки потеряна либо повторена")
			}
		})
	}
}

// Проверяет собственный срок остановки чатов, одновременную остановку API и удержание Store.
func TestShutdownUsesChatDeadlineAndKeepsStoreUntilChatJoins(t *testing.T) {
	// a моделирует приложение с раздельными владельцами чатов, API и Store.
	a := &Application{gate: make(chan struct{}, 1), done: make(chan struct{})}
	a.gate <- struct{}{}
	a.config.Chat.ShutdownTimeout = 50 * time.Millisecond
	// complete разрешает завершить работу под вторым вызовом Shutdown.
	complete := make(chan struct{})
	// firstWaitEnded сообщает, что первый вызов остановки чатов дождался собственного срока.
	firstWaitEnded := make(chan struct{})
	a.owners.chat = &stopOwner{name: "chat", close: func(ctx context.Context) stopResult {
		// Имитирует владельца, который остаётся в работе до подтверждения фактического завершения.
		if isClosed(complete) {
			return stopResult{joined: true}
		}
		<-ctx.Done()
		close(firstWaitEnded)
		return stopResult{err: ctx.Err()}
	}}
	// apiStopped подтверждает завершение API до освобождения чатов.
	apiStopped := make(chan struct{})
	a.owners.api = sharedOwner("api", func(context.Context) error {
		// Подтверждает, что независимому HTTP-владельцу передали команду завершения.
		close(apiStopped)
		return nil
	})
	// storeClosed сообщает об освобождении общего хранилища.
	storeClosed := make(chan struct{})
	a.owners.store = sharedOwner("store", func(context.Context) error {
		// Подтверждает, что общий Store больше не нужен прежним пользователям.
		close(storeClosed)
		return nil
	})
	// ctx задаёт общий срок, который больше отдельного chat.shutdown_timeout.
	// cancel освобождает таймер после обоих вызовов остановки.
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	// err содержит результат первой попытки, пока чат продолжает владеть Store.
	err := a.Shutdown(ctx)
	if !errors.Is(err, ErrPending) || !errors.Is(err, context.DeadlineExceeded) || ctx.Err() != nil {
		t.Fatalf("отдельный срок чатов не сработал: %v, общий срок: %v", err, ctx.Err())
	}
	if !isClosed(apiStopped) || isClosed(storeClosed) || isClosed(a.Done()) {
		t.Fatal("остановка API или порядок освобождения Store нарушены")
	}
	select {
	case <-firstWaitEnded:
	case <-ctx.Done():
		t.Fatal("тайм-аут не дошёл до владельца чатов")
	}
	close(complete)
	err = a.Shutdown(ctx)
	if errors.Is(err, ErrPending) || !errors.Is(err, context.DeadlineExceeded) || !isClosed(storeClosed) || !isClosed(a.Done()) {
		t.Fatalf("позднее завершение чатов не освободило Store: %v", err)
	}
}

// Проверяет независимую инициацию остановки GPU при зависшем менеджере и сохранение Store до позднего
// завершения менеджера.
func TestShutdownInitiatesIndependentOwnersAndRetainsShared(t *testing.T) {
	// output накапливает фактический JSON запроса, неподтверждённого и завершённого ожидания.
	output := &acceptanceLog{}
	// sink предоставляет действующий журнал, err сообщает об отказе его создания.
	sink, err := logging.New(logging.Config{}, output, output)
	if err != nil {
		t.Fatal(err)
	}
	// a моделирует приложение с отдельными владельцами менеджера, GPU и общего хранилища.
	a := &Application{gate: make(chan struct{}, 1), done: make(chan struct{}), sink: sink}
	a.gate <- struct{}{}
	a.owners.logger = sharedOwner("logger", sink.Close)
	// blocked удерживает остановку менеджера до проверки сохранности общих ресурсов.
	blocked := make(chan struct{})
	// releaseManager освобождает остановку после проверок либо при выходе по ошибке.
	releaseManager := sync.OnceFunc(func() {
		// Разрешает завершение задержанного владельца.
		close(blocked)
	})
	t.Cleanup(func() {
		// Присоединяет владельцев и закрывает журнал при раннем выходе из проверки.
		releaseManager()
		// cleanup задаёт отдельный срок остановки, cancel освобождает таймер.
		cleanup, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		// err сообщает об отказе завершения ресурсов теста.
		if err := a.Shutdown(cleanup); err != nil {
			t.Error(err)
		}
	})
	// started подтверждает начало остановки заблокированного менеджера.
	started := make(chan struct{})
	a.owners.manager = &stopOwner{name: "manager", close: func(context.Context) stopResult {
		// Удерживает остановку менеджера до разрешения теста, сообщая о её начале.
		close(started)
		<-blocked
		return stopResult{nil, true}
	}}
	// gpuStopped подтверждает независимую остановку GPU при ещё заблокированном менеджере.
	gpuStopped := make(chan struct{})
	a.owners.gpu = &stopOwner{name: "gpu", close: func(context.Context) stopResult {
		// Подтверждает независимый запуск остановки GPU при заблокированном менеджере.
		close(gpuStopped)
		return stopResult{nil, true}
	}}
	// sharedClosed сообщает о закрытии общего Store для проверки порядка после завершения менеджера.
	sharedClosed := make(chan struct{})
	a.owners.store = sharedOwner("store", func(context.Context) error {
		// Сообщает о закрытии общего хранилища для проверки порядка освобождения.
		close(sharedClosed)
		return nil
	})
	// ctx ограничивает первую попытку остановки 50 миллисекундами; cancel освобождает её таймер.
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	// err содержит результат первой остановки с ожидаемым ErrPending.
	if err := a.Shutdown(ctx); !errors.Is(err, ErrPending) {
		t.Fatalf("незавершённый Manager: %v", err)
	}
	<-started
	select {
	case <-gpuStopped:
	default:
		t.Fatal("GPU не получил независимую остановку")
	}
	select {
	case <-sharedClosed:
		t.Fatal("shared закрыт до join")
	default:
	}
	// ctx2 задаёт отдельную секунду для чтения записи pending и позднего завершения; stop освобождает таймер.
	ctx2, stop := context.WithTimeout(context.Background(), time.Second)
	defer stop()
	if a.shutdownLog == nil || !a.shutdownLog.wait(ctx2) {
		t.Fatal("первая остановка не записала запрос и неподтверждённый итог")
	}
	// before содержит записи до освобождения владельца. Подтверждение ресурсов здесь было бы ложным.
	before := applicationDiagnosticRecords(t, output, "application_shutdown", map[string]any{"operation": "shutdown"})
	releaseManager()
	if len(before) != 2 {
		t.Fatalf("ожидание остановки потеряло запрос или неподтверждённый этап: %v", before)
	}
	// request и pending различают однократные записи запроса и неподтверждённого итога.
	request, pending := before[0], before[1]
	if request["stage"] != "request" {
		request, pending = pending, request
	}
	if request["stage"] != "request" || pending["result"] != "pending" || pending["stage"] != "workers" ||
		pending["level"] != "WARN" || pending["error"] == nil {
		t.Fatalf("ожидание остановки потеряло незавершённый ресурс или причину: %v", before)
	}
	// err содержит результат повторной остановки после снятия блокировки менеджера.
	if err := a.Shutdown(ctx2); err != nil {
		t.Fatal(err)
	}
	if !isClosed(a.Done()) || !isClosed(sharedClosed) || !isClosed(sink.Done()) {
		t.Fatal("поздний join не завершил приложение")
	}
	// after сохраняет всю последовательность до окончательного закрытия журнала.
	after := applicationDiagnosticRecords(t, output, "application_shutdown", map[string]any{"operation": "shutdown"})
	if len(after) != 3 || after[2]["stage"] != "resources" || after[2]["result"] != "succeeded" || after[2]["level"] != "INFO" {
		t.Fatalf("повторная остановка не записала единственный подтверждённый итог: %v", after)
	}
}

// Проверяет повторное закрытие после ошибки завершённой работы с сохранением первой ошибки и
// подтверждением Done.
func TestShutdownPreservesHistoricalErrorAfterRepeatedClose(t *testing.T) {
	// a моделирует приложение с исторической ошибкой завершённого задания подготовки.
	a := &Application{gate: make(chan struct{}, 1), done: make(chan struct{})}
	a.gate <- struct{}{}
	// failure задаёт узнаваемую первую ошибку закрытия, которая должна сохраниться после успешного
	// повтора.
	failure := errors.New("ошибка завершённого задания")
	// attempts считает вызовы закрытия владельца для проверки одного допустимого повтора.
	attempts := 0
	a.owners.preparation = newStopOwner("preparation", func(context.Context) error {
		// Возвращает ошибку первой остановки и успех второй, проверяя сохранение исходной ошибки.

		attempts++
		if attempts == 1 {
			return failure
		}
		return nil
	})
	// ctx ограничивает сценарий повторной остановки секундой; cancel освобождает таймер.
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	// err содержит итог остановки, который сохраняет failure без ErrPending после подтверждённого
	// завершения.
	if err := a.Shutdown(ctx); !errors.Is(err, failure) || errors.Is(err, ErrPending) {
		t.Fatalf("историческая ошибка: %v", err)
	}
	if attempts != 2 || !isClosed(a.Done()) {
		t.Fatal("повтор Close не подтвердил join")
	}
}

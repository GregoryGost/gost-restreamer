package group

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"os"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GregoryGost/gost-restreamer/internal/core"
	"github.com/GregoryGost/gost-restreamer/internal/media"
	"github.com/GregoryGost/gost-restreamer/internal/media/ffmpeg"
	"github.com/GregoryGost/gost-restreamer/internal/monitoring"
	"github.com/GregoryGost/gost-restreamer/internal/monitoring/logging"
)

// TestFFmpegProgressIndependentOfLoggingLevel проверяет значения полного отчёта, разобранного из
// stdout дочернего процесса и опубликованного в снимке Session при INFO и DEBUG. Исходные фрагменты
// должны присутствовать целиком при DEBUG и отсутствовать при INFO.
func TestFFmpegProgressIndependentOfLoggingLevel(t *testing.T) {
	// report содержит известные значения, включая явный ноль и недоступное поле.
	const report = "frame=42\nfps=25.5\ntotal_size=211\nbitrate=123.5kbits/s\nout_time_us=1600042\ndup_frames=0\ndrop_frames=N/A\nspeed=1.5x\nprogress=end\n"
	// expectedParsed описывает поля отчёта CLI в исходных единицах измерения и без метки чтения.
	expectedParsed := ffmpeg.ProgressReport{
		Frame: 42, HasFrame: true, FPS: 25.5, HasFPS: true, TotalSizeBytes: 211, HasTotalSize: true,
		BitrateKbitsPerSecond: 123.5, HasBitrate: true, OutTimeUS: 1600042, HasOutTime: true,
		HasDupFrames: true, Speed: 1.5, HasSpeed: true, End: true,
	}
	// expected описывает точные значения и признаки присутствия полей в опубликованной телеметрии.
	expected := core.FFmpegProgress{
		Frame: core.OptionalUint64{Value: 42, Present: true}, FPS: core.OptionalFloat64{Value: 25.5, Present: true},
		TotalSizeBytes: core.OptionalUint64{Value: 211, Present: true}, BitrateBitsPerSecond: core.OptionalFloat64{Value: 123500, Present: true},
		OutTimeUS: core.OptionalInt64{Value: 1600042, Present: true}, DupFrames: core.OptionalUint64{Present: true},
		Speed: core.OptionalFloat64{Value: 1.5, Present: true}, End: true,
	}
	// level задаёт порог реального обработчика в отдельном изолированном запуске.
	for _, level := range []slog.Level{slog.LevelInfo, slog.LevelDebug} {
		t.Run(level.String(), func(t *testing.T) {
			// Запускает синтетический вывод через Supervisor и сборщик метрик при одном пороге журнала.

			// f содержит сохранённую Session с одним наблюдаемым работником и настройками Supervisor.
			f := runtimeUnitFixture(t)
			// ctx ограничивает процесс, выборку метрик и ожидание записи логов; cancel освобождает таймер.
			ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
			defer cancel()
			// err сообщает об отказе закрыть наблюдателя перед настройкой реестра телеметрии.
			if err := f.config.Observer.Close(ctx); err != nil {
				t.Fatal(err)
			}
			// limits задаёт бюджеты реестра, необходимого для публикации прогресса в снимке.
			limits := core.TelemetryLimits{MediaStaleAfter: time.Minute, Events: core.EventLimits{MaxEvents: 16, MaxPageSize: 16, MaxBytes: 1 << 20, MaxEventBytes: 16384}, MaxGPUDevices: 1, MaxGPUUUIDBytes: 64, MaxGPUBytes: 4096}
			// err сообщает об отказе включения оперативной телеметрии до открытия наблюдателей.
			if err := f.config.Core.ConfigureTelemetry(ctx, limits); err != nil {
				t.Fatal(err)
			}
			// err сообщает об отказах открытия наблюдателей и запуска фикстуры.
			var err error
			f.config.Observer, err = f.config.Core.OpenSessionObserver(ctx, f.config.Parent)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				// Закрывает наблюдателя после завершения сборщика.
				// err сообщает о невозможности закрыть наблюдателя.
				if err := f.config.Observer.Close(context.Background()); err != nil {
					t.Error(err)
				}
			})
			// config содержит настройки работника и включает разбор progress.
			config := f.config.Runtime.FFmpeg
			config.DiagnosticChunkBytes = 16
			config.Progress = ffmpeg.ProgressConfig{MaxLineBytes: 64, MaxReportBytes: 1024, MaxFields: 16}
			// owner разрешает запуск Supervisor от имени точного выполнения Session.
			owner, err := f.config.Core.BindExecutionOwner(ctx, f.config.Parent)
			if err != nil {
				t.Fatal(err)
			}
			// observer регистрирует работника FFmpeg внутри проверяемой группы.
			observer, err := f.config.Observer.OpenGroup(ctx, f.snapshot.Group.ID, f.snapshot.Profile.ID)
			if err != nil {
				t.Fatal(err)
			}
			// worker сохраняет состояние и метрики роли проигрывателя заглушки.
			worker, err := observer.OpenFFmpegRole(ctx, core.FFmpegFallbackPlayer)
			if err != nil {
				t.Fatal(err)
			}
			// attempt принимает метрики единственной физической попытки.
			attempt, err := worker.BeginAttempt(ctx, 1)
			if err != nil {
				t.Fatal(err)
			}
			// sampler выполняет штатную публикацию зарегистрированного источника метрик.
			sampler, err := monitoring.NewSessionSampler(ctx, monitoring.SamplerConfig{MaxSources: 2, StaleAfter: time.Minute, ShutdownTimeout: time.Second})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				// Ждёт завершения сборщика до освобождения хранилища фикстуры.
				// err сообщает об отказе завершения сборщика в его штатный срок.
				if err := sampler.Close(context.Background()); err != nil {
					t.Error(err)
				}
			})
			// output накапливает JSON-записи обоих выходов приложения до завершения дренирования.
			var output bytes.Buffer
			// sink фильтрует записи по порогу level, сохраняя штатную сериализацию байтов.
			sink, err := logging.New(logging.Config{Level: level}, &output, &output)
			if err != nil {
				t.Fatal(err)
			}
			// g связывает worker с журналом и публикует его метрики через sampler.
			g := &Group{config: f.config.Runtime, parent: f.config.Parent, id: f.snapshot.Group.ID, observer: observer}
			g.config.Logger, g.config.Sampler, g.config.MetricStaleAfter = sink.Logger(), sampler, time.Minute
			// supervisor запускает ровно одну команду, воспроизводящую поток progress.
			supervisor := newLoggingSupervisor(t, config)
			// drained закрывается, когда прочитаны все фрагменты диагностики.
			drained := g.drainDiagnostics(supervisor, g.ffmpegLogger(worker, core.FFmpegFallbackPlayer))
			t.Cleanup(func() {
				// Закрывает Supervisor, ждёт дочитывания и освобождает журнал даже при ошибке сценария.
				// cleanup ограничивает ожидание ресурсов, stop освобождает таймер.
				cleanup, stop := context.WithTimeout(context.Background(), 2*time.Second)
				defer stop()
				// err сообщает об отказе установки остановки либо очистки Supervisor.
				if err := supervisor.Stop(cleanup); err != nil {
					t.Error(err)
				}
				select {
				case <-drained:
				case <-cleanup.Done():
					t.Error(cleanup.Err())
				}
				// err сообщает об ошибке записи или завершения журнала.
				if err := sink.Close(cleanup); err != nil {
					t.Error(err)
				}
			})
			err = supervisor.Start(ctx, ffmpeg.Worker{SessionID: string(g.parent.SessionID), GroupID: string(g.id), Owner: owner,
				Input: func(context.Context, net.Conn, ffmpeg.Progress) error {
					// Сценарий проверяет отчёт stdout и не передаёт медиаданные на вход.
					return nil
				},
				Output: func(context.Context, net.Conn, ffmpeg.Progress) error {
					// Медиавыход в этой попытке пуст. Проверяемый отчёт поступает через stdout.
					return nil
				},
				Command: func(context.Context, ffmpeg.Attempt) (ffmpeg.Command, error) {
					// Печатает report в stdout из единственного аргумента, сохраняя его точные байты.
					return ffmpeg.Command{Binary: "/bin/sh", Args: []string{"-c", "printf '%s' \"$1\"", "progress-fixture", report}}, nil
				}})
			if err != nil {
				t.Fatal(err)
			}
			// result содержит исход физической попытки, включая подтверждение очистки.
			result, err := supervisor.Wait(ctx)
			if err != nil || !result.Clean || result.Attempts != 1 {
				t.Fatalf("исход синтетического процесса: %+v %v", result, err)
			}
			// parsed содержит независимый снимок разобранного отчёта перед публикацией сборщиком.
			parsed := supervisor.Snapshot()
			// fields содержит значения отчёта без зависящей от прогона метки получения.
			fields := parsed.Report
			fields.SampledAt = time.Time{}
			if !parsed.HasReport || parsed.Report.SampledAt.IsZero() || fields != expectedParsed || parsed.DroppedReports != 0 || parsed.DroppedDiagnostics != 0 {
				t.Fatalf("потерян отчёт stdout: %+v, исход попытки: %+v", parsed, result)
			}
			// binding удерживает соответствие единственной попытки Supervisor её текущему наблюдателю.
			var binding atomic.Pointer[attemptBinding]
			binding.Store(&attemptBinding{localID: 1, coreID: 1, observer: attempt})
			if err = g.registerFFmpegMetrics(supervisor, worker, &binding); err != nil {
				t.Fatal(err)
			}
			// got содержит опубликованные метрики из оперативного снимка Session.
			got := waitLoggedFFmpegProgress(t, ctx, f)
			if got.Status != core.MetricAvailable || !got.HasProgress || got.Progress != expected || !got.LastProgressAt.Equal(parsed.Report.SampledAt) || got.ProgressLosses != 0 || got.DiagnosticLosses != 0 {
				t.Fatalf("опубликованные метрики изменены: %+v", got)
			}
			select {
			case <-drained:
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			// fragments содержит исходные байты stdout, восстановленные из полей JSON.
			fragments := loggedFFmpegStdout(t, &output)
			if (level == slog.LevelInfo && len(fragments) != 0) || (level == slog.LevelDebug && string(fragments) != report) {
				t.Fatalf("неверный вывод stdout для %s: %q", level, fragments)
			}
		})
	}
}

// TestFFmpegAttemptLoggingKeepsIndependentFailureDuringStop запускает настоящий дочерний процесс
// и останавливает его после подключения UDS. Обычная отмена видна в DEBUG, а уже обнаруженная
// ошибка обработчика сохраняется в ERROR, если её возврат совпал с остановкой.
func TestFFmpegAttemptLoggingKeepsIndependentFailureDuringStop(t *testing.T) {
	// nativeFailure обозначает независимую ошибку обработчика UDS для проверки её сохранности.
	nativeFailure := errors.New("синтетический отказ чтения выходного потока")
	// failOutput определяет, завершился ли UDS-обработчик с независимой ошибкой.
	for _, failOutput := range []bool{false, true} {
		t.Run(map[bool]string{false: "expected_stop", true: "output_failure_before_stop"}[failOutput], func(t *testing.T) {
			// Каждый подтест создаёт Supervisor с собственным короткоживущим процессом и JSON-журналом.

			// f содержит точное выполнение Session и конфигурацию тестовой группы.
			f := runtimeUnitFixture(t)
			// ctx ограничивает весь сценарий; cancel освобождает его таймер.
			ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
			defer cancel()
			// lifetime задаёт время жизни Supervisor, stop запрашивает обычную отмену работника.
			lifetime, stop := context.WithCancel(ctx)
			defer stop()
			// owner разрешает запуск процесса от имени проверяемой Session. err сообщает об отказах сценария.
			owner, err := f.config.Core.BindExecutionOwner(ctx, f.config.Parent)
			if err != nil {
				t.Fatal(err)
			}
			// observer регистрирует работника проверяемой группы.
			observer, err := f.config.Observer.OpenGroup(ctx, f.snapshot.Group.ID, f.snapshot.Profile.ID)
			if err != nil {
				t.Fatal(err)
			}
			// worker сохраняет состояние проверяемой роли.
			worker, err := observer.OpenFFmpegRole(ctx, core.FFmpegFallbackPlayer)
			if err != nil {
				t.Fatal(err)
			}
			// attempt относится к единственной физической попытке.
			attempt, err := worker.BeginAttempt(ctx, 1)
			if err != nil {
				t.Fatal(err)
			}
			// stdout и stderr независимо содержат журналы ожидаемых и ошибочных исходов.
			var stdout, stderr bytes.Buffer
			// sink предоставляет действующий JSON-обработчик итогов Supervisor.
			sink, err := logging.New(logging.Config{Level: slog.LevelDebug}, &stdout, &stderr)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				// Закрывает журнал после Supervisor и проверяет ошибки вывода.
				// err сообщает об отказе закрытия журнала.
				if err := sink.Close(context.Background()); err != nil {
					t.Error(err)
				}
			})
			// g связывает локальную попытку с наблюдателем и реальным журналом.
			g := &Group{config: f.config.Runtime, parent: f.config.Parent, id: f.snapshot.Group.ID, observer: observer}
			g.config.Logger = sink.Logger()
			// binding удерживает соответствие результата попытки её текущему наблюдателю.
			var binding atomic.Pointer[attemptBinding]
			binding.Store(&attemptBinding{localID: 1, coreID: 1, observer: attempt, logger: g.ffmpegLogger(worker, core.FFmpegFallbackPlayer)})
			// config сохраняет конечные сроки Supervisor, оставляя время для контролируемой отмены.
			config := f.config.Runtime.FFmpeg
			config.StartupTimeout = 5 * time.Second
			// supervisor выполняет реальную физическую попытку и присоединяет её UDS-обработчики.
			supervisor := newLoggingSupervisor(t, config)
			// target передаёт путь уже открытого выходного UDS. entered сообщает о подключённом обработчике.
			target, entered := make(chan string, 1), make(chan struct{})
			// release разрешает обработчику вернуть ранее обнаруженную независимую ошибку.
			release := make(chan struct{})
			// outputFailure выбирает исход обработчика до запуска остановки.
			var outputFailure error
			if failOutput {
				outputFailure = nativeFailure
			}
			err = supervisor.Start(lifetime, ffmpeg.Worker{SessionID: string(g.parent.SessionID), GroupID: string(g.id), Owner: owner,
				Input: func(context.Context, net.Conn, ffmpeg.Progress) error {
					// Вход UDS в этом сценарии остаётся пустым.
					return nil
				},
				Output: func(attemptCtx context.Context, _ net.Conn, _ ffmpeg.Progress) error {
					// Фиксирует вход в обработчик. При независимом отказе задерживает передачу
					// уже известного результата до закрытия сокета при отмене.
					close(entered)
					if outputFailure != nil {
						select {
						case <-release:
						case <-ctx.Done():
						}
						return outputFailure
					}
					<-attemptCtx.Done()
					return attemptCtx.Err()
				},
				Command: func(_ context.Context, a ffmpeg.Attempt) (ffmpeg.Command, error) {
					// Передаёт тесту путь a.OutputPath и запускает процесс, который пишет
					// признак запуска перед блокирующим ожиданием отмены.
					target <- a.OutputPath
					return ffmpeg.Command{Binary: "/bin/sh", Args: []string{"-c", "printf started; exec /bin/sleep 30"}}, nil
				}, OnAttemptResult: g.observeAttemptResult(&binding)})
			if err != nil {
				t.Fatal(err)
			}
			for {
				// signal содержит очередное диагностическое событие, err сообщает о завершении очереди.
				signal, err := supervisor.NextDiagnostic(ctx)
				if err != nil {
					t.Fatal(err)
				}
				if signal.Kind == "stdout" && string(signal.Data) == "started" {
					break
				}
			}
			// conn содержит второй конец выходного UDS, принадлежащий тесту.
			conn, err := new(net.Dialer).DialContext(ctx, "unix", <-target)
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				// Закрывает тестовую сторону UDS.
				_ = conn.Close()
			}()
			select {
			case <-entered:
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			stop()
			// deadline ограничивает проверку физического закрытия UDS до выпуска ошибки.
			deadline, _ := ctx.Deadline()
			if err = conn.SetReadDeadline(deadline); err != nil {
				t.Fatal(err)
			}
			// err содержит EOF от закрытого Supervisor сокета.
			if _, err := conn.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
				t.Fatalf("отмена не закрыла выходной UDS: %v", err)
			}
			close(release)
			// result подтверждает физическую очистку. Классификацию независимой ошибки проверяет журнал ниже.
			result, err := supervisor.Wait(ctx)
			if err != nil || !result.Clean || result.Attempts != 1 {
				t.Fatalf("физическая попытка не завершена: %+v %v", result, err)
			}
			// output выбирает поток ожидаемого уровня, other содержит нежелательные записи другой важности.
			// level содержит требуемый уровень итоговой записи.
			output, other, level := &stdout, &stderr, "DEBUG"
			if failOutput {
				output, other, level = &stderr, &stdout, "ERROR"
			}
			// record содержит точный итог попытки FFmpeg из JSON.
			var record map[string]any
			if err = json.Unmarshal(output.Bytes(), &record); err != nil || record["msg"] != "ffmpeg_attempt" || record["operation"] != "attempt_result" || record["stopped"] != true || record["level"] != level || other.Len() != 0 {
				t.Fatalf("неверный уровень итога попытки: stdout=%s stderr=%s", &stdout, &stderr)
			}
			// loggedError содержит сериализованную причину результата попытки.
			loggedError, _ := record["error"].(string)
			if failOutput && !strings.Contains(loggedError, nativeFailure.Error()) {
				t.Fatalf("журнал потерял исходный отказ вывода: %+v", record)
			}
		})
	}
}

// TestGroupStateLoggingDuringStop проверяет активный отказ и отзыв допуска до отмены группы,
// вложенные ошибки прекращённых источников и закрытие переключателя после отмены.
func TestGroupStateLoggingDuringStop(t *testing.T) {
	// f содержит сохранённого владельца Session и конфигурацию переключателя.
	f := runtimeUnitFixture(t)
	// ctx отменяет наблюдение группы. cancel запускает штатную остановку.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// observer принимает статусы группы. err сообщает об отказе привязки или закрытия.
	observer, err := f.config.Observer.OpenGroup(ctx, f.snapshot.Group.ID, f.snapshot.Profile.ID)
	if err != nil {
		t.Fatal(err)
	}
	// owner даёт точный допуск Session, который тест отзывает раньше отмены группы.
	owner, err := f.config.Core.BindExecutionOwner(ctx, f.config.Parent)
	if err != nil {
		t.Fatal(err)
	}
	// sw предоставляет терминальный статус реального переключателя.
	sw, err := NewSwitcher(f.config.Runtime.Switcher)
	if err != nil {
		t.Fatal(err)
	}
	// output удерживает синхронные записи наблюдателя, а logger задаёт уровень DEBUG.
	var output bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&output, &slog.HandlerOptions{Level: slog.LevelDebug}))
	// g связывает статусы переключателя с этим наблюдателем и журналом.
	g := &Group{config: f.config.Runtime, parent: f.config.Parent, id: f.snapshot.Group.ID, observer: observer, owner: owner, switcher: sw}
	g.config.Logger = logger
	// now отмечает момент получения итогов обоих источников.
	now := time.Now()
	_ = sw.Fail(Live, 1, g.ownerSourceFailure(core.ErrStale), now)
	g.observeStatus(ctx, sw.Status())
	if err = owner.Revoke(ctx); err != nil {
		t.Fatal(err)
	}
	_ = sw.Fail(Live, 1, g.ownerSourceFailure(core.ErrStale), now)
	g.observeStatus(ctx, sw.Status())
	// attemptCtx воспроизводит отмену UDS раньше группы, stopAttempt отменяет только читателя.
	attemptCtx, stopAttempt := context.WithCancel(ctx)
	stopAttempt()
	// readErr проверяет обе причины чтения до отмены группы при уже отозванном владельце.
	for _, readErr := range []error{net.ErrClosed, io.EOF} {
		// err содержит исход разбора fMP4, который передаётся Switcher с известной причиной.
		err := g.readOutputOwned(attemptCtx, brokenOutput{failure: readErr}, Fallback, 1, core.MediaFormat{}, nil, nil, nil, false)
		if !errors.Is(err, readErr) {
			t.Fatalf("утрачена причина чтения: %v, ожидалась %v", err, readErr)
		}
		g.observeStatus(ctx, sw.Status())
	}
	cancel()
	_ = sw.Fail(Live, 1, sourceFailure(ErrFeedEnded, true), now)
	_ = sw.Fail(Fallback, 1, net.ErrClosed, now)
	g.observeStatus(ctx, sw.Status())
	_ = sw.Fail(Fallback, 1, sourceFailure(ErrFeed, true), now)
	g.observeStatus(ctx, sw.Status())
	// failure сохраняет самостоятельный отказ даже рядом с остановленным источником.
	failure := errors.New("синтетический отказ переключения")
	_ = sw.Fail(Live, 1, failure, now)
	g.observeStatus(ctx, sw.Status())
	if err = sw.Close(); err != nil {
		t.Fatal(err)
	}
	g.observeStatus(ctx, sw.Status())
	// records содержит состояния в порядке синхронных вызовов, levels задаёт ожидаемый уровень каждого.
	records := strings.Split(strings.TrimSpace(output.String()), "\n")
	levels := []string{"ERROR", "DEBUG", "DEBUG", "ERROR", "DEBUG", "DEBUG", "ERROR", "DEBUG"}
	if len(records) != len(levels) || !strings.Contains(records[6], failure.Error()) ||
		!strings.Contains(records[7], media.ErrRouterClosed.Error()) {
		t.Fatalf("неверные уровни события group_state: %s", &output)
	}
	// i выбирает итоговое состояние, level задаёт его уровень по ожидаемой причине.
	for i, level := range levels {
		if !strings.Contains(records[i], `"level":"`+level+`"`) {
			t.Fatalf("событие group_state %d, ожидался %s: %s", i, level, records[i])
		}
	}
}

// brokenOutput воспроизводит первую ошибку чтения UDS до любых пакетов.
type brokenOutput struct {
	// Conn сохраняет остальные методы интерфейса. Demuxer вызывает только Read.
	net.Conn
	// failure содержит выбранную причину возврата Read.
	failure error
}

// Read возвращает заранее заданную ошибку, не заполняя буфер.
func (c brokenOutput) Read([]byte) (int, error) { return 0, c.failure }

// newLoggingSupervisor задаёт отдельный короткий временный путь UDS для config и создаёт Supervisor.
// Очистка после теста t ждёт работника и удаляет принадлежащий ему каталог.
func newLoggingSupervisor(t *testing.T, config ffmpeg.Config) *ffmpeg.Supervisor {
	t.Helper()
	// baseParent задаёт временный корень, где путь UDS укладывается в системный предел Darwin.
	baseParent := os.TempDir()
	if runtime.GOOS == "darwin" {
		baseParent = "/tmp"
	}
	// base содержит каталог только этого запуска; err сообщает об отказах подготовки.
	base, err := os.MkdirTemp(baseParent, "group-progress-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		// Удаляет временный каталог после завершения Supervisor.
		// err сообщает об отказе удалить временный каталог.
		if err := os.RemoveAll(base); err != nil {
			t.Error(err)
		}
	})
	config.BaseDir = base
	// supervisor владеет очередями и временными сокетами одного теста.
	supervisor, err := ffmpeg.New(config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		// Ждёт Supervisor и проверяет результат его очистки до удаления каталога.
		// err сообщает об отказе остановки либо очистки Supervisor.
		if err := supervisor.Stop(context.Background()); err != nil {
			t.Error(err)
		}
	})
	return supervisor
}

// waitLoggedFFmpegProgress возвращает первое опубликованное измерение работника из снимка f.
// Таймер ограничивает пробу готовности сроком ctx, при отказе чтения тест t завершается.
func waitLoggedFFmpegProgress(t *testing.T, ctx context.Context, f runtimeFixture) core.FFmpegMetrics {
	t.Helper()
	// tick задаёт частоту чтения снимка в ожидании штатной публикации сборщика.
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for {
		// snapshot содержит текущие наблюдения Session, err сообщает об отказе чтения.
		snapshot, err := f.config.Core.RuntimeSnapshot(ctx, f.config.Observer.SessionFence())
		if err != nil {
			t.Fatal(err)
		}
		if len(snapshot.FFmpeg) == 1 && snapshot.FFmpeg[0].Metrics != nil {
			return *snapshot.FFmpeg[0].Metrics
		}
		select {
		case <-ctx.Done():
			t.Fatal("сборщик не опубликовал прогресс", ctx.Err())
		case <-tick.C:
		}
	}
}

// loggedFFmpegStdout соединяет полные фрагменты stdout из output в порядке JSON-записей,
// проверяя уровень, формат восстановления и границы фрагментации. При ошибке завершает тест t.
func loggedFFmpegStdout(t *testing.T, output *bytes.Buffer) []byte {
	t.Helper()
	// decoder читает записи уже дочитанной очереди диагностики.
	decoder := json.NewDecoder(output)
	// data собирает исходные байты; chunks считает фрагменты для обнаружения потери границ.
	var data []byte
	chunks := 0
	for {
		// record принимает поля одной записи, необходимые для восстановления stdout.
		var record struct {
			// Event различает диагностику процесса и остальные события.
			Event string `json:"msg"`
			// Level содержит уровень текущего фрагмента.
			Level string `json:"level"`
			// Operation отличает stdout от stderr и прочих диагностических операций.
			Operation string `json:"operation"`
			// Data содержит обратимое представление исходного фрагмента.
			Data struct {
				// Encoding содержит обозначение формата сериализации байтов.
				Encoding string `json:"encoding"`
				// Bytes содержит фрагмент после декодирования JSON base64.
				Bytes []byte `json:"bytes"`
			} `json:"data"`
		}
		// err различает конец вывода и отказ разбора JSON.
		if err := decoder.Decode(&record); errors.Is(err, io.EOF) {
			if chunks == 1 {
				t.Fatal("диагностический отчёт потерял фрагментацию")
			}
			return data
		} else if err != nil {
			t.Fatal(err)
		}
		if record.Event != "ffmpeg_diagnostic" || record.Operation != "stdout" {
			continue
		}
		if record.Level != "DEBUG" || record.Data.Encoding != "base64" || len(record.Data.Bytes) == 0 || len(record.Data.Bytes) > 16 {
			t.Fatalf("неверный фрагмент stdout: %+v", record)
		}
		chunks++
		data = append(data, record.Data.Bytes...)
	}
}

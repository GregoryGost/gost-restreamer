package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/GregoryGost/gost-restreamer/internal/core"
	"github.com/GregoryGost/gost-restreamer/internal/monitoring/logging"
	"github.com/GregoryGost/gost-restreamer/internal/storage"
)

// TestApplicationReadyWhileStartupObservationIsBlocked проверяет возврат Start
// и фактическую готовность HTTP во время медленной записи о сборке или Recover.
func TestApplicationReadyWhileStartupObservationIsBlocked(t *testing.T) {
	// helper нужен для штатного создания владельца процессов в обоих запусках.
	helper := acceptanceHelper(t)
	// event выбирает отдельную точку задержки физического stdout.
	for _, event := range []string{"application_starting", "storage_recovery"} {
		t.Run(event, func(t *testing.T) {
			// Запускает настоящее приложение и проверяет готовность до освобождения вывода.
			// c изолирует слушатели, данные и ресурсы процессов этого запуска.
			c := acceptanceConfig(t, helper)
			// output удерживает первую запись выбранного события.
			output := &blockedLifecycleLog{event: event, entered: make(chan struct{}), release: make(chan struct{})}
			// release разрешает физическую запись также при аварийной очистке.
			release := sync.OnceFunc(func() {
				// Освобождает выбранную запись ровно один раз.
				close(output.release)
			})
			// stderr собирает ошибки отдельно от удерживаемого stdout.
			stderr := &acceptanceLog{}
			// deps сохраняет штатные слушатели и меняет только получателей журнала.
			deps := acceptanceDependencies(stderr)
			deps.logger = func(c logging.Config) (*logging.Sink, error) {
				// Направляет INFO в управляемый stdout и сохраняет ошибки отдельно.
				return logging.New(c, output, stderr)
			}
			// ctx задаёт конечный срок проверки, cancel прерывает запуск при раннем выходе.
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			// startupResult передаёт владельца приложения и исход его сборки.
			type startupResult struct {
				// app сохраняет ресурсы запущенного или частично собранного приложения.
				app *Application
				// err сообщает об отказе сборки.
				err error
			}
			// result позволяет Start вернуться независимо от порядка проверок в тесте.
			result := make(chan startupResult, 1)
			// current заполняется один раз при получении результата Start.
			var current startupResult
			// received показывает, остался ли результат запуска для присоединения при очистке.
			var received bool
			t.Cleanup(func() {
				// Освобождает запись, присоединяет Start и закрывает приобретённые им ресурсы.
				release()
				cancel()
				if !received {
					select {
					case current = <-result:
					case <-time.After(5 * time.Second):
						t.Error("горутина запуска не завершилась после освобождения вывода")
					}
				}
				if current.app != nil {
					acceptanceStop(t, current.app)
				}
			})
			go func() {
				// Передаёт фактический итог Start и владельца для последующей остановки.
				// a содержит владельца приложения, err сообщает об исходе запуска.
				a, err := start(ctx, c, deps)
				result <- startupResult{app: a, err: err}
			}()
			select {
			case <-output.entered:
			case <-ctx.Done():
				t.Fatal("наблюдение запуска не поступило в журнал")
			}
			select {
			case current = <-result:
				received = true
			case <-ctx.Done():
				t.Fatal("задержка журнала удержала возврат Start")
			}
			if current.app == nil || current.err != nil || current.app.IngestAddress() == "" {
				t.Fatalf("Start не вернул готового владельца: %v", current.err)
			}
			// ready отражает ответ фактического HTTP-слушателя, пока выбранная запись удерживается.
			ready := acceptanceHTTP(t, current.app, http.MethodGet, "/health/ready", "", http.StatusOK)
			if ready["status"] != "ready" {
				t.Fatalf("управление недоступно при задержке журнала: %v", ready)
			}
			release()
			acceptanceStop(t, current.app)
			if len(applicationDiagnosticRecords(t, &output.output, event, map[string]any{"level": "INFO"})) != 1 {
				t.Fatal("остановка не дождалась единственной задержанной записи запуска")
			}
		})
	}
}

// TestApplicationDiagnosticsFollowStorageRecovery сопоставляет JSON с исходом реального
// открытия, включая отказ до Recover и откат из-за ошибки внутри Recover.
func TestApplicationDiagnosticsFollowStorageRecovery(t *testing.T) {
	// helper используется штатной точкой входа и собран во временном каталоге теста.
	helper := acceptanceHelper(t)
	// scenario выбирает границу отказа открытия либо успешный запуск.
	for _, scenario := range []string{"ready", "before_recovery", "recovery_rollback"} {
		t.Run(scenario, func(t *testing.T) {
			// Пропускает изолированное хранилище через startup и сверяет стадию с журналом.
			// ctx задаёт контекст операций фикстуры и штатного запуска.
			ctx := context.Background()
			// c указывает отдельные временные каталоги данных, выполнения и helper.
			c := acceptanceConfig(t, helper)
			// output накапливает JSON приложения в порядке записи.
			output := &acceptanceLog{}
			// deps направляет настоящий журнал в output и привязывает только свободные loopback-порты.
			deps := acceptanceDependencies(output)
			// wantStage называет фактическую границу ошибки сборки.
			var wantStage string
			// queuedGeneration обозначает поколение, чьё прерывание должно откатиться.
			var queuedGeneration core.ID
			switch scenario {
			case "before_recovery":
				// existing удерживает файловую блокировку того же пути, err сообщает об отказе фикстуры.
				existing, err := storage.Open(ctx, c.DatabasePath(), c.StorageOptions())
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() {
					// Освобождает внешнего владельца тестовой БД после отрицательного сценария.
					// err сообщает об отказе физического закрытия.
					if err := existing.Close(); err != nil {
						t.Error(err)
					}
				})
				wantStage = "store"
			case "recovery_rollback":
				queuedGeneration = seedApplicationRecoveryFault(t, ctx, c.DatabasePath(), c.StorageOptions())
				wantStage = "storage_recovery"
			}
			// a владеет ресурсами реального приложения, err сообщает об исходе запуска.
			a, err := start(ctx, c, deps)
			if a == nil {
				t.Fatalf("приложение не дошло до приобретения журнала: %v", err)
			}
			t.Cleanup(func() {
				// Завершает ресурсы приложения и проверяет Done при любом исходе утверждений.
				acceptanceStop(t, a)
			})
			if (err == nil) != (wantStage == "") {
				t.Fatalf("неожиданный итог запуска: %v", err)
			}
			// incarnation берётся у фактического владельца при успешном открытии.
			var incarnation string
			if wantStage == "" {
				incarnation = a.store.Incarnation()
			}
			acceptanceStop(t, a)

			// starting и shutdown подтверждают обе стороны жизненного цикла во всех сценариях.
			starting := applicationDiagnosticRecords(t, output, "application_starting", map[string]any{"level": "INFO", "operation": "startup", "result": "started"})
			shutdown := applicationDiagnosticRecords(t, output, "application_shutdown", map[string]any{"operation": "shutdown"})
			if len(starting) != 1 || len(shutdown) != 2 || shutdown[0]["stage"] != "request" || shutdown[0]["result"] != "started" ||
				shutdown[1]["level"] != "INFO" || shutdown[1]["stage"] != "resources" || shutdown[1]["result"] != "succeeded" {
				t.Fatalf("потеряны границы запуска или подтверждённого освобождения: %v %v", starting, shutdown)
			}
			// recovery, ready и failures отделяют физическое восстановление, готовность и отказ запуска.
			recovery := applicationDiagnosticRecords(t, output, "storage_recovery", map[string]any{"component": "storage", "operation": "recover"})
			ready := applicationDiagnosticRecords(t, output, "application_started", map[string]any{"operation": "startup", "result": "started_serving"})
			failures := applicationDiagnosticRecords(t, output, "application_error", map[string]any{"operation": "startup"})
			if wantStage == "" {
				if len(failures) != 0 || len(ready) != 1 || len(recovery) != 1 || incarnation == "" ||
					recovery[0]["result"] != "succeeded" || recovery[0]["level"] != "INFO" || recovery[0]["incarnation"] != incarnation ||
					ready[0]["incarnation"] != incarnation || shutdown[1]["incarnation"] != incarnation {
					t.Fatalf("исход восстановления и запуск потеряли общего владельца: recovery=%v ready=%v failures=%v shutdown=%v", recovery, ready, failures, shutdown)
				}
				return
			}
			if len(ready) != 0 || len(failures) != 1 || failures[0]["stage"] != wantStage ||
				failures[0]["result"] != "failed" || failures[0]["level"] != "ERROR" || failures[0]["error"] == nil {
				t.Fatalf("отказ запуска не отразил физическую стадию: ready=%v failures=%v", ready, failures)
			}
			if scenario == "before_recovery" && len(recovery) != 0 {
				t.Fatalf("при отказе блокировки SQLite операция Recover отсутствовала: %v", recovery)
			}
			if scenario == "recovery_rollback" {
				if len(recovery) != 1 || recovery[0]["result"] != "failed" || recovery[0]["level"] != "ERROR" ||
					recovery[0]["incarnation"] == "" || recovery[0]["incarnation"] == nil {
					t.Fatalf("Recover завершился откатом: %v", recovery)
				}
				// reason сохраняет причину ошибки SQLite, а ok подтверждает её строковое представление.
				reason, ok := recovery[0]["error"].(string)
				if !ok || !strings.Contains(reason, core.ErrCorrupt.Error()) || !errors.Is(err, core.ErrCorrupt) {
					t.Fatalf("потеряна причина отката: %v", recovery)
				}
				assertApplicationRecoveryRolledBack(t, ctx, c.DatabasePath(), queuedGeneration)
			}
		})
	}
}

// seedApplicationRecoveryFault оставляет сохранённое задание прежнего владельца и
// повреждает нагрузку его Asset во временной SQLite по указанному path. Recover
// успевает изменить поколение в транзакции перед попыткой прочитать этот Asset.
func seedApplicationRecoveryFault(t *testing.T, ctx context.Context, path string, options storage.Options) core.ID {
	t.Helper()
	// store владеет SQLite до закрытия, err переносит ошибки подготовки фикстуры.
	store, err := storage.Open(ctx, path, options)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		// Закрывает хранилище, если подготовка прервалась до освобождения блокировки.
		// err сообщает об отказе освобождения.
		if err := store.Close(); err != nil {
			t.Error(err)
		}
	})
	// svc создаёт реальные доменные строки, которые следующее открытие будет восстанавливать.
	svc, err := core.NewService(store, store.Incarnation())
	if err != nil {
		t.Fatal(err)
	}
	// asset содержит заглушку, для которой следующее открытие должно снять указатель pending.
	asset, err := svc.CreateAsset(ctx, "Подготовка прежнего владельца")
	if err != nil {
		t.Fatal(err)
	}
	// generation содержит принятое, ещё не выданное поколение.
	generation, err := svc.ReservePreparation(ctx, core.PreparationRequest{AssetID: asset.ID, ExpectedRevision: asset.Revision, Kind: core.AssetImage, GeneratorVersion: core.CurrentFallbackGeneratorVersion})
	if err != nil {
		t.Fatal(err)
	}
	if err = store.Close(); err != nil {
		t.Fatal(err)
	}
	// db меняет только нагрузку одной строки во временном файле без изменения схемы.
	db, err := sql.Open("sqlite3", path)
	if err != nil {
		t.Fatal(err)
	}
	// execErr сообщает об отказе подстановки синтетической повреждённой нагрузки.
	_, execErr := db.ExecContext(ctx, "UPDATE fallback_assets SET payload=? WHERE id=?", []byte("synthetic corrupt asset"), asset.ID)
	if err = errors.Join(execErr, db.Close()); err != nil {
		t.Fatal(err)
	}
	return generation.ID
}

// assertApplicationRecoveryRolledBack независимо читает проекции SQL и проверяет,
// что неуспешный Recover не прервал queuedGeneration и не снял указатель pending.
func assertApplicationRecoveryRolledBack(t *testing.T, ctx context.Context, path string, queuedGeneration core.ID) {
	t.Helper()
	// db читает временную БД без повторного запуска Recover, err хранит отказ открытия.
	db, err := sql.Open("sqlite3", path)
	if err != nil {
		t.Fatal(err)
	}
	// state и pending сохраняют проекции поколения и его заглушки после отката.
	var state, pending string
	err = db.QueryRowContext(ctx, "SELECT g.state,a.pending_generation_id FROM fallback_generations g JOIN fallback_assets a ON a.id=g.asset_id WHERE g.id=?", queuedGeneration).Scan(&state, &pending)
	if err = errors.Join(err, db.Close()); err != nil || state != string(core.PreparationQueued) || pending != string(queuedGeneration) {
		t.Fatalf("неуспешное восстановление изменило очередь: state=%s pending=%s err=%v", state, pending, err)
	}
}

// applicationDiagnosticRecords читает все полные JSON-записи output, проверяет поля want
// у события event и возвращает совпавшие записи в порядке вывода.
func applicationDiagnosticRecords(t *testing.T, output *acceptanceLog, event string, want map[string]any) []map[string]any {
	t.Helper()
	// decoder разбирает фактический вывод приложения, включая посторонние события.
	decoder := json.NewDecoder(strings.NewReader(output.text()))
	// records содержит накопленные записи запрошенного события.
	var records []map[string]any
	for {
		// record принимает одно событие JSON.
		var record map[string]any
		// err различает конец потока и испорченную запись.
		if err := decoder.Decode(&record); errors.Is(err, io.EOF) {
			return records
		} else if err != nil {
			t.Fatal(err)
		}
		if record["msg"] == event {
			// key называет проверяемое поле, value содержит его контрактное значение.
			for key, value := range want {
				if record[key] != value {
					t.Fatalf("%s: поле %s получило %v, ожидалось %v: %v", event, key, record[key], value, record)
				}
			}
			records = append(records, record)
		}
	}
}

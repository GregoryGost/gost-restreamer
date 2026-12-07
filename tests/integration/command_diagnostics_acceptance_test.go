package integration

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/GregoryGost/gost-restreamer/internal/api"
	"github.com/GregoryGost/gost-restreamer/internal/core"
	"github.com/GregoryGost/gost-restreamer/internal/media/ffmpeg"
	"github.com/GregoryGost/gost-restreamer/internal/monitoring/logging"
)

// TestCommandDiagnosticsDistinguishHTTPReceiptFromExecution сравнивает принятие HTTP,
// независимое чтение SQLite и строки общего JSON-журнала для успеха и отказа запуска.
func TestCommandDiagnosticsDistinguishHTTPReceiptFromExecution(t *testing.T) {
	// helper запускает управляемый медиапроцесс в сценарии успешного исполнения.
	helper := sessionAcceptanceBuildHelper(t)
	// level выбирает порог производственного журнала для контроля DEBUG-записей.
	for _, level := range []slog.Level{slog.LevelInfo, slog.LevelDebug} {
		t.Run(level.String(), func(t *testing.T) {
			// Прогоняет HTTP-управление через живой менеджер и сравнивает диагностические исходы.

			// receiver принимает RTMP единственного тестового назначения на loopback.
			receiver, _ := newPublisherReceiver(t, false)
			// f содержит временную SQLite, локальные файлы и подготовленный комплект.
			f := newSessionAcceptanceFixture(t, helper, []string{"rtmp://" + receiver.listener.Addr().String() + "/live"}, []int{0})
			// sink использует настоящий обработчик приложения, err сообщает об отказах сценария.
			sink, err := logging.New(logging.Config{Level: level}, &f.logs, &f.logs)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				// После API и менеджера закрывает общий журнал и проверяет результат записи.
				// ctx ограничивает ожидание, cancel освобождает таймер.
				ctx, cancel := context.WithTimeout(context.Background(), time.Second)
				defer cancel()
				// err сообщает об ошибке журнала при закрытии.
				if err := sink.Close(ctx); err != nil {
					t.Error(err)
				}
			})
			// wantStatus, wantOutcome и wantLevel задают результат фактической команды, отдельный от HTTP 202.
			wantStatus, wantOutcome, wantLevel := core.CommandSucceeded, "succeeded", "INFO"
			// nativeFailure содержит синтетическую причину, выбранную для полного локального вывода.
			nativeFailure := errors.New("synthetic start player fault")
			if level == slog.LevelDebug {
				wantStatus, wantOutcome, wantLevel = core.CommandFailed, "failed", "WARN"
				f.config.Group.Player = func(context.Context, string, *os.File, ffmpeg.Attempt) (ffmpeg.Command, error) {
					// Отклоняет создание проигрывателя после приёма команды без запуска внешнего процесса.
					return ffmpeg.Command{}, nativeFailure
				}
			}
			f.config.Logger = sink.Logger()
			f.launch(t)
			// a принимает реальный HTTP-запрос поверх менеджера с тем же общим журналом.
			a := integrationAPIWithLogger(t, f, sink.Logger())
			// path и requestID определяют адрес и смысловую идентичность команды.
			path, requestID := "/streams/"+string(f.stream.ID)+"/start", "diagnostic-start"
			// accepted возвращена маршрутом 202; terminal читается независимо из хранилища.
			accepted := startProfileReasonRequest[api.ReceiptDTO](t, a, http.MethodPost, path, map[string]any{"request_id": requestID, "destination_ids": []core.ID{f.destinations[0].ID}}, http.StatusAccepted)
			terminal := sessionAcceptanceReceipt(t, f.service, core.ID(accepted.ID), wantStatus)
			// records сохраняет все записи команды к моменту появления её подтверждённого итога.
			var records []map[string]any
			sessionAcceptanceWait(t, func() bool {
				// Ждёт вывод после COMMIT, проверяя появление записи завершения без задержек по таймеру.
				records = commandDiagnosticRecords(t, &f.logs, requestID)
				// record содержит очередную запись, связанную с командой.
				for _, record := range records {
					if record["msg"] == "session_command" && record["phase"] == "completion" {
						return true
					}
				}
				return false
			})
			// receipt, completed, requested и issued разделяют ответ 202, итог, детали запроса и выдачу.
			var receipt, completed, requested, issued map[string]any
			// record содержит событие HTTP-границы или долговечного управления.
			for _, record := range records {
				switch {
				case record["msg"] == "api_command" && record["outcome"] == "receipt_returned":
					receipt = record
				case record["msg"] == "api_command" && record["outcome"] == "requested":
					requested = record
				case record["msg"] == "session_command" && record["phase"] == "completion":
					completed = record
				case record["msg"] == "session_command" && record["outcome"] == "issued":
					issued = record
				default:
					t.Fatalf("неожиданный диагностический исход принятой команды: %v", record)
				}
			}
			if receipt["status"] != float64(http.StatusAccepted) || receipt["command_id"] != accepted.ID || receipt["level"] != "INFO" ||
				receipt["session_id"] != accepted.SessionID || receipt["stream_id"] != string(f.stream.ID) || receipt["command_status"] != accepted.Status {
				t.Fatalf("запись HTTP потеряла исход возврата квитанции: %v; HTTP %+v", receipt, accepted)
			}
			if completed["command_id"] != accepted.ID || completed["session_id"] != accepted.SessionID || completed["stream_id"] != string(f.stream.ID) ||
				completed["attempt"] != float64(terminal.Attempt) || completed["command_status"] != string(terminal.Status) ||
				completed["outcome"] != wantOutcome || completed["level"] != wantLevel {
				t.Fatalf("итог выполнения не совпал с долговечной квитанцией: %v; SQLite %+v", completed, terminal)
			}
			if level == slog.LevelInfo {
				if len(records) != 2 || requested != nil || issued != nil {
					t.Fatalf("INFO пропустил подробности запроса или выдачи: %v", records)
				}
				assertOutputStopDiagnostics(t, a, f, receiver, terminal)
				return
			}
			// ids содержит выбранные назначения в подробной записи HTTP, ok проверяет форму массива.
			ids, ok := requested["destination_ids"].([]any)
			if len(records) != 4 || requested["level"] != "DEBUG" || requested["stream_id"] != string(f.stream.ID) ||
				!ok || len(ids) != 1 || ids[0] != string(f.destinations[0].ID) || issued["level"] != "DEBUG" ||
				issued["command_id"] != accepted.ID || issued["command_status"] != string(core.CommandIssued) ||
				issued["attempt"] != float64(terminal.Attempt) {
				t.Fatalf("DEBUG потерял выбранные поля запроса или попытки: %v", records)
			}
			// reason сохраняет полную синтетическую причину в локальном журнале.
			reason, _ := completed["error"].(string)
			if terminal.FailureReason == nil || completed["reason"] != string(terminal.FailureReason.Code) ||
				!strings.Contains(reason, nativeFailure.Error()) {
				t.Fatalf("отказ запуска потерял причину: %v; SQLite %+v", completed, terminal)
			}

			// rejectedRequest идентифицирует попытку обратиться к отсутствующему потоку.
			rejectedRequest := "diagnostic-rejected-start"
			// problem возвращает безопасную HTTP-причину без выдачи квитанции.
			problem := startProfileReasonRequest[api.ProblemDTO](t, a, http.MethodPost, "/streams/test-missing-stream/start",
				map[string]any{"request_id": rejectedRequest, "destination_ids": []core.ID{}}, http.StatusNotFound)
			// rejected содержит подробность проверенного запроса и его отказ без события исполнения.
			rejected := commandDiagnosticRecords(t, &f.logs, rejectedRequest)
			if problem.Code == "" || len(rejected) != 2 || rejected[0]["outcome"] != "requested" ||
				rejected[1]["level"] != "WARN" || rejected[1]["outcome"] != "rejected" || rejected[1]["status"] != float64(http.StatusNotFound) ||
				rejected[1]["reason"] != problem.Code || rejected[1]["stream_id"] != "test-missing-stream" || rejected[1]["command_id"] != nil {
				t.Fatalf("отказ HTTP ошибочно получил квитанцию либо потерял причину: %v; API %+v", rejected, problem)
			}
		})
	}
}

// assertOutputStopDiagnostics ждёт реальных RTMP-сообщений перед остановкой выхода и
// сверяет результат HTTP и подтверждение очистки для одного назначения текущей Session.
func assertOutputStopDiagnostics(t *testing.T, a *api.API, f *sessionAcceptanceFixture, receiver *publisherReceiver, parent core.CommandReceipt) {
	t.Helper()
	receiver.wait(t, func(m []publisherWireMessage) bool {
		// Подтверждает установленную публикацию и передачу полезных данных до команды остановки.
		return publisherMediaCount(m) >= 8
	})
	// output содержит фактически работавший выход перед командой остановки.
	output := f.outputs(t, parent.SessionID)[0]
	// requestID и path адресуют отдельную команду и точную вложенную цель.
	requestID := "diagnostic-stop-output"
	path := "/sessions/" + string(parent.SessionID) + "/outputs/" + string(output.ID) + "/stop"
	// accepted возвращена API. stopped читается из SQLite после подтверждённой остановки.
	accepted := startProfileReasonRequest[api.ReceiptDTO](t, a, http.MethodPost, path, map[string]string{"request_id": requestID}, http.StatusAccepted)
	stopped := sessionAcceptanceReceipt(t, f.service, core.ID(accepted.ID), core.CommandSucceeded)
	// after содержит сохраняемые намерение и подтверждение освобождения ресурсов выхода, err сообщает об отказе чтения.
	after, err := f.service.GetOutput(context.Background(), output.ID)
	if err != nil || after.DesiredRunning || after.CleanupPending {
		t.Fatalf("успешная квитанция не подтвердила остановку и освобождение выхода: %+v %v", after, err)
	}
	// records хранит обе INFO-записи независимо от порядка их выдачи разными горутинами.
	var records []map[string]any
	sessionAcceptanceWait(t, func() bool {
		// Ожидает вывод результата очистки, который следует за фиксацией SQLite.
		records = commandDiagnosticRecords(t, &f.logs, requestID)
		return len(records) >= 2
	})
	if len(records) != 2 || records[0]["msg"] == records[1]["msg"] {
		t.Fatalf("события отдельной остановки выхода неоднозначны: %v", records)
	}
	// record содержит результат HTTP или подтверждённый итог очистки той же команды.
	for _, record := range records {
		if record["command_id"] != accepted.ID || record["session_id"] != string(parent.SessionID) ||
			record["stream_id"] != string(f.stream.ID) || record["output_id"] != string(output.ID) ||
			record["destination_id"] != string(output.Snapshot.Destination.ID) ||
			record["operation"] != string(core.CommandStopOutput) || record["level"] != "INFO" {
			t.Fatalf("команда выхода потеряла точного владельца: %v", record)
		}
		switch record["msg"] {
		case "api_command":
			if record["outcome"] != "receipt_returned" || record["status"] != float64(http.StatusAccepted) {
				t.Fatalf("потерян отдельный результат принятия выхода: %v", record)
			}
		case "session_command":
			if record["phase"] != "cleanup_confirmed" || record["outcome"] != "succeeded" ||
				record["command_status"] != string(stopped.Status) || record["output_generation"] != float64(stopped.OutputGeneration) {
				t.Fatalf("потеряно подтверждение очистки выхода по точному поколению: %v", record)
			}
		}
	}
}

// commandDiagnosticRecords возвращает согласованный снимок событий управления, относящихся
// к requestID. Ошибка разбора или потеря записи делает проверку результата недостоверной.
func commandDiagnosticRecords(t *testing.T, output *sessionAcceptanceLog, requestID string) []map[string]any {
	t.Helper()
	output.mu.Lock()
	defer output.mu.Unlock()
	if output.dropped != 0 {
		t.Fatalf("фикстура потеряла %d байт диагностического вывода", output.dropped)
	}
	// decoder разбирает снимок журнала без потребления буфера других проверок.
	decoder := json.NewDecoder(bytes.NewReader(output.data.Bytes()))
	// records накапливает события HTTP и Session для одной смысловой команды.
	var records []map[string]any
	for {
		// record принимает одно JSON-событие независимо от его уровня.
		var record map[string]any
		// err различает конец снимка и ошибку декодирования очередной строки.
		if err := decoder.Decode(&record); errors.Is(err, io.EOF) {
			return records
		} else if err != nil {
			t.Fatal(err)
		}
		if record["request_id"] == requestID && (record["msg"] == "api_command" || record["msg"] == "session_command") {
			records = append(records, record)
		}
	}
}

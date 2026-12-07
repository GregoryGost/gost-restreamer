package api_test

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/GregoryGost/gost-restreamer/internal/api"
	"github.com/GregoryGost/gost-restreamer/internal/core"
	"github.com/GregoryGost/gost-restreamer/internal/monitoring/logging"
)

// observedStartPort возвращает заданную квитанцию и сообщает о получении команды из HTTP.
type observedStartPort struct {
	// Commands обслуживает остальные команды штатным сервисом фикстуры.
	api.Commands
	// called передаёт порту теста первый вызов с разобранным запросом.
	called chan core.StartSessionRequest
	// receipt содержит заранее заданный результат допуска.
	receipt core.CommandReceipt
}

// StartSession передаёт наблюдателю запрос r и возвращает квитанцию без запуска медиатракта.
func (p observedStartPort) StartSession(_ context.Context, r core.StartSessionRequest) (core.CommandReceipt, error) {
	p.called <- r
	return p.receipt, nil
}

// commandDiagnosticWriter позволяет задержать передачу JSON-записи за пределами API.
type commandDiagnosticWriter func([]byte) (int, error)

// Write передаёт целую строку p управляемому тестом получателю.
func (w commandDiagnosticWriter) Write(p []byte) (int, error) { return w(p) }

// TestCommandPortAcceptsBeforeRequestedDiagnosticWrite проверяет вызов порта
// до освобождения DEBUG-записи и фактическую выдачу его квитанции клиенту.
func TestCommandPortAcceptsBeforeRequestedDiagnosticWrite(t *testing.T) {
	// received принимает запись в момент входа в физический вывод.
	received := make(chan map[string]any, 1)
	// released разрешает продолжение задержанного вывода.
	released := make(chan struct{})
	// release освобождает stdout также при раннем завершении проверки.
	release := sync.OnceFunc(func() {
		// Однократно разрешает получателю вернуть управление.
		close(released)
	})
	// sink использует действительный JSON-обработчик, err сообщает об отказе его создания.
	sink, err := logging.New(logging.Config{Level: slog.LevelDebug}, commandDiagnosticWriter(func(p []byte) (int, error) {
		// Удерживает только DEBUG requested и передаёт тесту точные данные записи.
		// record содержит одну строку JSON до её физического завершения.
		var record map[string]any
		// err сообщает об ошибке формата записи.
		if err := json.Unmarshal(p, &record); err != nil {
			return 0, err
		}
		if record["msg"] == "api_command" && record["outcome"] == "requested" {
			select {
			case received <- record:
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
	t.Cleanup(func() {
		// Закрывает журнал в независимом сроке после присоединения HTTP-обработчика.
		// ctx ограничивает ожидание записи, cancel освобождает таймер.
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		// err сообщает об отказе закрытия или физического вывода.
		if err := sink.Close(ctx); err != nil {
			t.Error(err)
		}
	})
	// now задаёт обычные представимые временные метки синтетической квитанции.
	now := time.Now().UTC()
	// port наблюдает разобранный запрос и возвращает заданный результат принятия.
	port := observedStartPort{
		called: make(chan core.StartSessionRequest, 1),
		receipt: core.CommandReceipt{Record: core.Record{ID: "accepted-start", Revision: 1, CreatedAt: now, UpdatedAt: now},
			RequestID: "observed-start", Kind: core.CommandStartSession, TargetID: "synthetic-stream",
			SessionID: "accepted-session", Status: core.CommandPending},
	}
	// f регистрирует те же маршруты и промежуточные обработчики, что и обычный API.
	f := newAPIAcceptanceFixture(t, func(c *api.Config) {
		// Подставляет наблюдаемый порт запуска и оставляет штатные остальные зависимости.
		port.Commands = c.Commands
		c.Commands = port
		c.Logger = sink.Logger()
	})
	// request содержит допустимое тело запроса запуска с явным выбором назначения.
	request := httptest.NewRequest(http.MethodPost, api.Prefix+"/streams/synthetic-stream/start",
		strings.NewReader(`{"request_id":"observed-start","destination_ids":["synthetic-destination"]}`))
	request.Header.Set("Content-Type", "application/json")
	// response сохраняет статус, Location и тело после завершения обработчика.
	response := httptest.NewRecorder()
	// done закрывается после полного возврата HTTP-обработчика.
	done := make(chan struct{})
	t.Cleanup(func() {
		// Разрешает запись при раннем выходе и присоединяет обработчик до закрытия API.
		release()
		apiAcceptanceAwait(t, done)
	})
	go func() {
		// Выполняет настоящий HTTP-маршрут параллельно с наблюдением порта и вывода.
		defer close(done)
		f.api.ServeHTTP(response, request)
	}()
	select {
	// record подтверждает, что задержка относится к нужной подробности исходного запроса.
	case record := <-received:
		if record["level"] != "DEBUG" || record["request_id"] != port.receipt.RequestID ||
			record["stream_id"] != string(port.receipt.TargetID) || record["operation"] != string(core.CommandStartSession) {
			t.Fatalf("потеряны поля запроса при записи DEBUG: %v", record)
		}
	case <-done:
		t.Fatal("обработчик завершился без записи requested")
	case <-time.After(3 * time.Second):
		t.Fatal("журнал не получил запись requested")
	}
	select {
	// got содержит наблюдаемый вызов порта. Писатель по-прежнему удерживает requested.
	case got := <-port.called:
		if got.RequestID != port.receipt.RequestID || got.StreamID != port.receipt.TargetID ||
			!slices.Equal(got.DestinationIDs, []core.ID{"synthetic-destination"}) {
			t.Fatalf("порт получил другую команду: %+v", got)
		}
	default:
		t.Fatal("вывод DEBUG requested удержал принятие команды")
	}
	release()
	apiAcceptanceAwait(t, done)
	// body содержит фактически выданную квитанцию после освобождения вывода.
	body := apiAcceptanceJSON(t, response)
	if response.Code != http.StatusAccepted || response.Header().Get("Location") != api.Prefix+"/commands/accepted-start" ||
		body["id"] != string(port.receipt.ID) || body["status"] != string(core.CommandPending) {
		t.Fatalf("HTTP потерял квитанцию принятой команды: %d %v", response.Code, body)
	}
}

package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/GregoryGost/gost-restreamer/internal/api"
	"github.com/GregoryGost/gost-restreamer/internal/core"
)

// TestChatSSELogsDeliveredMessageOverTCP проверяет, что зарегистрированный GET пишет
// в переданный API журнал точный JSON доставленного кадра и идентификатор потока из пути.
func TestChatSSELogsDeliveredMessageOverTCP(t *testing.T) {
	// ctx ограничивает создание потока и TCP-подписку, cancel завершает запрос при раннем отказе.
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	defer cancel()
	// output хранит JSON-записи API до завершения сетевого обработчика.
	var output bytes.Buffer
	// logger направляет записи уровня DEBUG в журнал, принадлежащий только этому тесту.
	logger := slog.New(slog.NewJSONHandler(&output, &slog.HandlerOptions{Level: slog.LevelDebug}))
	// fixture владеет временной SQLite, handler обслуживает чат с переданным журналом.
	fixture, handler, _ := newChatStreamSelfFixture(t, core.DefaultChatLimits(), logger)
	// stream даёт сохранённый ID экземпляра, err сообщает об отказе создать его во временной базе.
	stream, err := fixture.service.CreateStream(ctx, core.Stream{Name: "Журнал чата", PublicationKey: "chat-event-log"})
	if err != nil {
		t.Fatal(err)
	}
	// root выбирает ту же ленту для управляющих команд и публичной подписки.
	root := "/chat/streams/" + string(stream.ID)
	// server принимает запросы на выделенном проверке loopback-порту.
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	// response содержит TCP-ответ уже открытой SSE-подписки на путь этого потока.
	response := acceptanceChatHTTP(t, ctx, server, api.Prefix+root+"/events", nil, false)
	// frames проверяет HTTP-заголовки и читает полные SSE-кадры из ответа.
	frames := acceptanceOpenChatFrames(t, response)

	// Первый кадр генератор публикует при запуске. Остановка сохраняет эту запись в ленте.
	requireChatTestInterval(t, handler, root, `{"interval_ms":60000}`, "60000")
	apiAcceptanceRequest(t, handler, http.MethodPost, root+"/test/stop", "", http.StatusNoContent)
	// wire содержит кадр, включая строку data в том виде, в котором её получил HTTP-клиент.
	_, wire := frames.next(t, "chat.message")
	// payload содержит точный JSON из третьей строки проверенного SSE-кадра.
	payload := strings.TrimPrefix(strings.Split(wire, "\n")[2], "data: ")
	cancel()
	// Закрытие сервера дожидается SSE-обработчика. После этого журнал можно читать без гонки с записью.
	server.Close()

	// record принимает структурированную запись и сохраняет payload как исходную строку JSON.
	var record map[string]any
	if err = json.Unmarshal(output.Bytes(), &record); err != nil {
		t.Fatalf("Ожидалась одна JSON-запись доставки, получено %q (%v)", output.String(), err)
	}
	if record["msg"] != "chat_message_sent" || record["level"] != "DEBUG" ||
		record["provider"] != "test" || record["stream_id"] != string(stream.ID) {
		t.Fatalf("Неверное событие журнала, уровень, площадка или поток: %v", record)
	}
	if record["payload"] != payload {
		t.Fatalf("Журнал содержит payload %q, клиент получил data %q", record["payload"], payload)
	}
}

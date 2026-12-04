package api

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/GregoryGost/gost-restreamer/internal/core"
)

const (
	// chatLogStreamID задаёт идентификатор входного маршрута независимо от идентификаторов в сообщении.
	chatLogStreamID core.ID = "stream-chat-log"
	// chatLogText сочетает многобайтовые символы со знаками и переводом строки, которые JSON экранирует.
	chatLogText = "Привет 😀 <b>&</b> \"кавычки\" \\\nновая строка"
)

// TestChatMessageLogMatchesFlushedSSE сверяет JSON журнала с ответом SSE для
// каждой площадки. На уровне INFO событие доходит до транспорта без записи в журнал.
func TestChatMessageLogMatchesFlushedSSE(t *testing.T) {
	// provider выбирает площадку, сведения о которой должны попасть в запись.
	for _, provider := range []core.ChatProvider{core.ChatYouTube, core.ChatTwitch, core.ChatVKVideoLive} {
		// level определяет порог журнала. Каждый подтест создаёт отдельный транспорт и отправляет один кадр.
		for _, level := range []slog.Level{slog.LevelDebug, slog.LevelInfo} {
			t.Run(string(provider)+"/"+level.String(), func(t *testing.T) {
				// transport хранит байты и момент Flush, output отправляет кадр с выбранным порогом.
				transport, output := newChatLogTestWriter(level)
				// event содержит сообщение выбранной площадки с непустыми полями корреляции.
				event := chatLogTestMessage(provider)
				// err сообщает об отказе транспорта.
				if err := output.event(t.Context(), event); err != nil {
					t.Fatalf("Отправка сообщения завершилась ошибкой: %v", err)
				}
				if transport.flushCalls != 1 || !transport.Flushed {
					t.Fatalf("Ожидался один успешный Flush, вызовов = %d, завершён = %t", transport.flushCalls, transport.Flushed)
				}
				assertChatLogFlushOrder(t, transport)
				// payload содержит точный JSON из строки data, уже переданной транспорту.
				payload := chatLogTestPayload(t, transport.Body.String(), "chat.message")
				// wire принимает значения курсора и текста для проверки, что SSE сохранил оба поля.
				var wire struct {
					// Cursor передаёт ту же позицию, что и строка id.
					Cursor string `json:"cursor"`
					// Message хранит сообщение внутри оболочки события.
					Message struct {
						// Text содержит исходную строку после декодирования JSON.
						Text string `json:"text"`
					} `json:"message"`
				}
				// err сообщает о нарушении формы JSON события.
				if err := json.Unmarshal([]byte(payload), &wire); err != nil {
					t.Fatalf("Некорректный JSON кадра: %v", err)
				}
				if wire.Cursor != string(event.Cursor) || wire.Message.Text != chatLogText {
					t.Fatalf("После декодирования кадра получены cursor=%q и text=%q", wire.Cursor, wire.Message.Text)
				}
				if level == slog.LevelInfo {
					if transport.logs.Len() != 0 {
						t.Fatalf("Уровень INFO записал сообщение чата: %s", &transport.logs)
					}
					return
				}
				assertChatMessageSentLog(t, transport.logs.Bytes(), payload, event)
			})
		}
	}
}

// TestChatMessageLogAtSSEFailureBoundaries проверяет, что запись об отправке
// требует полного кадра chat.message и успешного Flush даже при отказе очистки срока.
func TestChatMessageLogAtSSEFailureBoundaries(t *testing.T) {
	// failed обозначает синтетический отказ на выбранном этапе транспорта.
	failed := errors.New("отказ тестового транспорта")
	// tc задаёт один сценарий отказа, замены кадра либо отправки служебного события.
	for _, tc := range []struct {
		// name называет сценарий в выводе go test.
		name string
		// writeErr возвращается при отказе Write.
		writeErr error
		// shortWrite моделирует Write без ошибки, который принял на байт меньше длины кадра.
		shortWrite bool
		// flushErr возвращается после полной записи кадра, когда Flush не удаётся.
		flushErr error
		// resetErr возвращается при снятии срока записи после попытки отправки.
		resetErr error
		// smallFrameLimit заставляет заменить сообщение кадром resync_required.
		smallFrameLimit bool
		// controlEvent выбирает служебный кадр chat.cleared вместо сообщения.
		controlEvent bool
		// wantErr задаёт ожидаемую причину завершения отправки.
		wantErr error
		// wantFlush задаёт ожидаемое количество вызовов Flush.
		wantFlush int
		// wantFrame задаёт вид кадра, для которого Flush завершился успешно.
		wantFrame string
		// wantLog отмечает подтверждённую отправку самого сообщения.
		wantLog bool
	}{
		{name: "write_error", writeErr: failed, wantErr: failed},
		{name: "short_write", shortWrite: true, wantErr: io.ErrShortWrite},
		{name: "flush_error", flushErr: failed, wantErr: failed, wantFlush: 1},
		{name: "deadline_reset_error", resetErr: failed, wantErr: failed, wantFlush: 1, wantFrame: "chat.message", wantLog: true},
		{name: "frame_limit", smallFrameLimit: true, wantErr: core.ErrObservationLimit, wantFlush: 1, wantFrame: "resync_required"},
		{name: "control_event", controlEvent: true, wantFlush: 1, wantFrame: "chat.cleared"},
	} {
		// Подтест отправляет ровно один кадр через транспорт с отказом, заданным в tc.
		t.Run(tc.name, func(t *testing.T) {
			// transport вводит отказ и принимает журнал, output использует настоящую логику отправки.
			transport, output := newChatLogTestWriter(slog.LevelDebug)
			transport.writeErr = tc.writeErr
			transport.shortWrite = tc.shortWrite
			transport.flushErr = tc.flushErr
			transport.resetErr = tc.resetErr
			// event по умолчанию содержит сообщение, которое должно поместиться в штатный кадр.
			event := chatLogTestMessage(core.ChatTwitch)
			if tc.smallFrameLimit {
				output.limit = 256
			}
			if tc.controlEvent {
				event = core.ChatEvent{Kind: core.ChatEventCleared, Cursor: event.Cursor}
			}
			// err содержит результат отправки и может включать ошибку снятия срока.
			if err := output.event(t.Context(), event); !errors.Is(err, tc.wantErr) {
				t.Fatalf("Ошибка отправки = %v, ожидалась %v", err, tc.wantErr)
			}
			if transport.flushCalls != tc.wantFlush {
				t.Fatalf("Вызовов Flush = %d, ожидалось %d", transport.flushCalls, tc.wantFlush)
			}
			if tc.wantFlush != 0 {
				assertChatLogFlushOrder(t, transport)
			}
			// payload сохраняет JSON успешно сброшенного кадра для сверки с журналом.
			var payload string
			if tc.wantFrame != "" {
				if !transport.Flushed {
					t.Fatal("Транспорт не завершил ожидаемый Flush")
				}
				payload = chatLogTestPayload(t, transport.Body.String(), tc.wantFrame)
			}
			if tc.wantLog {
				assertChatMessageSentLog(t, transport.logs.Bytes(), payload, event)
			} else if transport.logs.Len() != 0 {
				t.Fatalf("В журнале появилась запись без отправки chat.message: %s", &transport.logs)
			}
		})
	}
}

// chatLogTestMessage возвращает принятую запись площадки provider с постоянными
// идентификаторами и временем, чтобы проверка не зависела от часов или сервисов площадок.
func chatLogTestMessage(provider core.ChatProvider) core.ChatEvent {
	return core.ChatEvent{
		Kind: core.ChatEventMessage, Cursor: "cursor-chat-log", SessionID: "session-chat-log",
		Message: &core.ChatMessage{
			ChatIncomingMessage: core.ChatIncomingMessage{
				Provider: provider, ChannelID: "channel-chat-log", ProviderMessageID: "message-chat-log",
				Author: core.ChatAuthor{ID: "author-chat-log", DisplayName: "Автор"}, Kind: core.ChatMessageText,
				Text: chatLogText, Parts: []core.ChatPart{{Kind: core.ChatPartText, Text: chatLogText}},
			},
			SessionID: "session-chat-log", ChatSourceID: "source-chat-log", Seq: 1,
			ReceivedAt: time.Unix(1_800_000_000, 0).UTC(),
		},
	}
}

// chatLogTestPayload возвращает байты строки data из принятого транспортом кадра.
// frame содержит весь ответ, kind задаёт ожидаемый вид события для проверки обрамления.
func chatLogTestPayload(t *testing.T, frame, kind string) string {
	t.Helper()
	// data содержит строку JSON с завершающим разделителем после удаления id и event.
	// found показывает, что транспорт получил ожидаемые строки id, event и data.
	data, found := strings.CutPrefix(frame, "id: cursor-chat-log\nevent: "+kind+"\ndata: ")
	// payload содержит полезную нагрузку без разделителя, complete отмечает завершённость кадра.
	payload, complete := strings.CutSuffix(data, "\n\n")
	if !found || !complete || strings.Contains(payload, "\n") || !json.Valid([]byte(payload)) {
		t.Fatalf("Некорректный кадр SSE для %s: %q", kind, frame)
	}
	return payload
}

// assertChatMessageSentLog проверяет единственную запись JSON-журнала. logLine содержит
// вывод обработчика журнала, payload получен из SSE, event задаёт идентификаторы сообщения.
func assertChatMessageSentLog(t *testing.T, logLine []byte, payload string, event core.ChatEvent) {
	t.Helper()
	// entry содержит декодированную запись журнала, чтобы внешнее JSON-экранирование
	// не влияло на сравнение точных байтов вложенного payload.
	var entry map[string]any
	// err сообщает об отсутствии ровно одного декодируемого объекта журнала.
	if err := json.Unmarshal(logLine, &entry); err != nil {
		t.Fatalf("Ожидалась одна запись JSON-журнала: %v, получено %q", err, logLine)
	}
	// field называет проверяемый атрибут, want задаёт его точное значение.
	for field, want := range map[string]string{
		"msg": "chat_message_sent", "level": "DEBUG", "payload": payload,
		"provider": string(event.Message.Provider), "stream_id": string(chatLogStreamID), "session_id": string(event.SessionID),
		"channel_id": event.Message.ChannelID, "provider_message_id": event.Message.ProviderMessageID,
	} {
		if entry[field] != want {
			t.Errorf("Поле журнала %s = %v, ожидалось %q", field, entry[field], want)
		}
	}
}

// assertChatLogFlushOrder сверяет состояние transport при входе в Flush с
// результатом отправки. К этому моменту все байты кадра уже должны быть у транспорта.
func assertChatLogFlushOrder(t *testing.T, transport *chatLogTestTransport) {
	t.Helper()
	if transport.bodyBytesAtFlush != transport.Body.Len() || transport.logBytesAtFlush != 0 {
		t.Fatalf("При входе в Flush байтов кадра = %d из %d, байтов журнала = %d",
			transport.bodyBytesAtFlush, transport.Body.Len(), transport.logBytesAtFlush)
	}
}

// chatLogTestTransport принимает SSE-кадры в памяти и позволяет независимо
// вызвать отказ записи, сброса HTTP-буфера либо снятия срока записи.
type chatLogTestTransport struct {
	// ResponseRecorder хранит переданные байты и признак успешного Flush.
	*httptest.ResponseRecorder
	// logs принимает вывод настоящего JSON-обработчика журнала.
	logs bytes.Buffer
	// bodyBytesAtFlush запоминает количество байтов кадра при входе в Flush.
	bodyBytesAtFlush int
	// logBytesAtFlush запоминает длину журнала внутри вызова Flush.
	logBytesAtFlush int
	// flushCalls учитывает попытки Flush, включая завершившиеся ошибкой.
	flushCalls int
	// writeErr задаёт отказ записи до передачи байтов кадра.
	writeErr error
	// shortWrite оставляет последний байт кадра неотправленным.
	shortWrite bool
	// flushErr задаёт ошибку сброса HTTP-буфера.
	flushErr error
	// resetErr задаёт ошибку снятия срока записи.
	resetErr error
}

// newChatLogTestWriter связывает локальный транспорт с настоящим ResponseController
// и JSON-обработчиком журнала. level задаёт порог журнала отдельно для каждой отправки.
func newChatLogTestWriter(level slog.Level) (*chatLogTestTransport, chatHTTPWriter) {
	// transport хранит принятый кадр и журнал одной отправки.
	transport := &chatLogTestTransport{ResponseRecorder: httptest.NewRecorder()}
	return transport, chatHTTPWriter{
		writer: transport, control: http.NewResponseController(transport), timeout: time.Second, limit: 4096,
		logger: slog.New(slog.NewJSONHandler(&transport.logs, &slog.HandlerOptions{Level: level})), streamID: chatLogStreamID,
	}
}

// Write возвращает заданную ошибку или передаёт frame в ResponseRecorder.
// При частичной записи сохраняет только принятые байты и возвращает их количество.
func (w *chatLogTestTransport) Write(frame []byte) (int, error) {
	if w.writeErr != nil {
		return 0, w.writeErr
	}
	if w.shortWrite {
		frame = frame[:len(frame)-1]
	}
	return w.ResponseRecorder.Write(frame)
}

// FlushError фиксирует объём кадра и журнала при входе в Flush, затем передаёт
// Flush в ResponseRecorder либо возвращает заданную ошибку.
func (w *chatLogTestTransport) FlushError() error {
	w.flushCalls++
	w.bodyBytesAtFlush = w.Body.Len()
	w.logBytesAtFlush = w.logs.Len()
	if w.flushErr != nil {
		return w.flushErr
	}
	w.Flush()
	return nil
}

// SetWriteDeadline принимает установку срока. Нулевой deadline означает снятие
// срока после попытки отправки и может вернуть настроенную ошибку.
func (w *chatLogTestTransport) SetWriteDeadline(deadline time.Time) error {
	if deadline.IsZero() {
		return w.resetErr
	}
	return nil
}

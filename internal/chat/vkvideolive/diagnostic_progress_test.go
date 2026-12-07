package vkvideolive

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"testing"

	"github.com/GregoryGost/gost-restreamer/internal/core"
	"github.com/coder/websocket"
)

// progressLogWriter передаёт запись реального JSON-обработчика сценарию теста.
type progressLogWriter func([]byte) (int, error)

// Write передаёт полный JSON data проверке порядка и возвращает её результат.
func (write progressLogWriter) Write(data []byte) (int, error) { return write(data) }

// TestSubscribeCompletesWhileConnectLogWriteIsBlocked проверяет, что после ACK connect
// клиент успевает обменяться ACK subscribe и сообщить CONNECTED без записи лога connect.
func TestSubscribeCompletesWhileConnectLogWriteIsBlocked(t *testing.T) {
	// ctx ограничивает ожидание этапов локального обмена, cancel останавливает чтение.
	ctx, cancel := context.WithTimeout(t.Context(), fixtureTimeout)
	defer cancel()
	// writing получает сигнал входа в запись DEBUG, release освобождает её после проверки.
	writing := make(chan struct{}, 1)
	release := make(chan struct{})
	// subscribed закрывается только после отправки сервером точного ACK подписки.
	subscribed := make(chan struct{})
	// adapter открывает настоящее TLS-соединение и выполняет Centrifugo на локальном сервере.
	adapter := newSocketProtocolFixture(t, core.DefaultChatLimits(),
		// Обработчик DevAPI выдаёт синтетический токен соединения.
		func(w http.ResponseWriter, r *http.Request) { fixtureDefaultSocketToken(t, w, r) },
		// Обработчик сокета проверяет connect, возвращает ACK и сверяет параметры subscribe.
		func(ctx context.Context, conn *websocket.Conn) {
			// command содержит subscribe с точным ID, ok отмечает успешный протокольный обмен.
			command, ok := fixtureAcceptConnect(t, ctx, conn,
				// Ответ привязывает ACK connect к фактически полученному id.
				func(id int64) bool { return writeFixtureText(t, ctx, conn, fixtureConnectReply(id)) })
			if !ok || !writeFixtureText(t, ctx, conn, fixtureSubscribeReply(command.ID)) {
				return
			}
			close(subscribed)
			<-conn.CloseRead(ctx).Done()
		})
	// write удерживает только DEBUG-запись connect. Другие операции записываются без задержки.
	write := progressLogWriter(func(data []byte) (int, error) {
		if bytes.Contains(data, []byte(`"operation":"centrifugo.connect"`)) && bytes.Contains(data, []byte(`"level":"DEBUG"`)) {
			select {
			case writing <- struct{}{}:
			default:
			}
			<-release
		}
		return len(data), nil
	})
	adapter.logger = slog.New(slog.NewJSONHandler(write, &slog.HandlerOptions{Level: slog.LevelDebug}))
	// sink получает статусы с фактическим токеном попытки, finished получает итог чтения.
	sink := newFixtureReadSink(t)
	finished := make(chan error, 1)
	// Горутина запускает чтение, пока тест проверяет сетевые запросы и удерживает вывод.
	go func() { finished <- adapter.Read(ctx, fixtureReadRequest(), sink) }()
	// При любом исходе закрывает запись и ждёт завершения клиента до очистки сервера.
	defer func() {
		cancel()
		close(release)
		// err сообщает исход отменённого чтения после освобождения записи.
		if err := <-finished; !t.Failed() && !errors.Is(err, context.Canceled) {
			t.Errorf("Чтение завершилось с ошибкой %v после подтверждения подписки", err)
		}
	}()

	waitFixtureSignal(t, writing)
	select {
	case <-subscribed:
	case <-ctx.Done():
		t.Fatal("Запись DEBUG для connect задержала команду subscribe")
	}
	select {
	// event содержит первый статус читателя в тихом чате.
	case event := <-sink.events:
		if event.state != core.ChatConnected || event.reason != core.ChatReasonNone {
			t.Fatalf("После ACK subscribe ожидался CONNECTED, получено %+v", event)
		}
	case <-ctx.Done():
		t.Fatal("ACK subscribe не дал CONNECTED при удерживаемой записи DEBUG")
	}
}

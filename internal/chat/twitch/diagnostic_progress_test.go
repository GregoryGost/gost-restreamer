package twitch

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GregoryGost/gost-restreamer/internal/core"
)

// progressLogWriter передаёт запись реального JSON-обработчика сценарию теста.
type progressLogWriter func([]byte) (int, error)

// Write передаёт полный JSON data проверке порядка и возвращает её результат.
func (write progressLogWriter) Write(data []byte) (int, error) { return write(data) }

// TestEventSubConfirmsHelixWhileWelcomeLogWriteIsBlocked проверяет, что приветствие
// приводит к POST Helix с точным ID сокета и CONNECTED до освобождения вывода DEBUG.
func TestEventSubConfirmsHelixWhileWelcomeLogWriteIsBlocked(t *testing.T) {
	// ctx ограничивает ожидания по одному соединению, cancel останавливает клиент и сервер.
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	// fixture принимает реальный WSS Upgrade и HTTPS POST на локальном порту.
	fixture := newSocketTestFixture(t, ctx, core.DefaultChatLimits())
	// writing получает сигнал входа в запись DEBUG, release освобождает её после проверки.
	writing := make(chan struct{}, 1)
	release := make(chan struct{})
	// write удерживает только запись о приветствии. Другие операции записываются без задержки.
	write := progressLogWriter(func(data []byte) (int, error) {
		if bytes.Contains(data, []byte(`"operation":"eventsub.welcome"`)) && bytes.Contains(data, []byte(`"level":"DEBUG"`)) {
			select {
			case writing <- struct{}{}:
			default:
			}
			<-release
		}
		return len(data), nil
	})
	fixture.adapter.logger = slog.New(slog.NewJSONHandler(write, &slog.HandlerOptions{Level: slog.LevelDebug}))
	// overlaps считает сокеты повторного подключения. sink и finished наблюдают клиентское чтение.
	var overlaps atomic.Int32
	sink, finished := startSocketTestRead(t, ctx, fixture, socketTestReadRequest(&overlaps))
	// При любом исходе освобождает writer и ждёт завершения клиентского чтения.
	defer func() {
		cancel()
		close(release)
		// err сообщает исход отменённого чтения после освобождения записи.
		if err := <-finished; !t.Failed() && !errors.Is(err, context.Canceled) {
			t.Errorf("Чтение завершилось с ошибкой %v после подтверждения Helix", err)
		}
	}()

	// sessionID связывает выданное приветствие с действительным запросом Helix.
	const sessionID = "socket-log-progress"
	// peer содержит уже принятое тестовым сервером соединение.
	peer := awaitTwitchSignal(t, ctx, fixture.peers)
	peer.welcome(t, ctx, sessionID, 10)
	select {
	// call содержит отправленный клиентом POST, который ждёт ответа теста.
	case call := <-fixture.calls:
		if call.sessionID != sessionID {
			t.Fatalf("Helix получил ID сокета %q, ожидался %q", call.sessionID, sessionID)
		}
		sink.allowConnected.Store(true)
		call.acknowledge(sessionID, "subscription-log-progress")
	case <-ctx.Done():
		t.Fatal("Удерживаемая запись приветствия задержала запрос Helix")
	}
	awaitTwitchSignal(t, ctx, writing)
	// status подтверждает тихую подписку, пока запись о приветствии ещё удерживается.
	status := sink.awaitState(t, ctx, core.ChatConnected)
	if status.reason != core.ChatReasonNone || sink.prematureConnected.Load() {
		t.Fatalf("CONNECTED не соответствует принятой подписке Helix: %+v", status)
	}
}

// TestEventSubHandoverSurvivesBlockedCredentialRetryLog проверяет два момента
// временного отказа OAuth относительно запроса EventSub на перенос подписки.
func TestEventSubHandoverSurvivesBlockedCredentialRetryLog(t *testing.T) {
	// Подтест передаёт отказ OAuth до запроса переноса и удерживает DEBUG до смены сокета.
	t.Run("before_reconnect", func(t *testing.T) {
		testEventSubHandoverWithBlockedCredentialLog(t, "chat_provider_retry", true)
	})
	// Подтест передаёт отказ OAuth после открытия нового сокета, пока тот ждёт session_welcome.
	t.Run("during_reconnect", func(t *testing.T) {
		testEventSubHandoverWithBlockedCredentialLog(t, "chat_provider_retry", false)
	})
}

// TestEventSubHandoverSurvivesBlockedCredentialHTTPLog проверяет, что ответ HTTP 503
// от /oauth2/validate во время переноса не мешает доставке со старого сокета до
// нового session_welcome и последующему завершению переноса при удержанном DEBUG.
func TestEventSubHandoverSurvivesBlockedCredentialHTTPLog(t *testing.T) {
	testEventSubHandoverWithBlockedCredentialLog(t, "chat_provider_request", false)
}

// testEventSubHandoverWithBlockedCredentialLog удерживает запись event о проверке OAuth.
// При rejectBeforeReconnect тест дожидается блокировки записи и затем запрашивает
// перенос. Иначе он даёт проверке завершиться после открытия нового сокета и
// ждёт сообщения со старого сокета до нового приветствия. Оба сценария проверяют
// закрытие старого сокета и возврат допуска до освобождения DEBUG, затем доставку
// по той же подписке с нового сокета.
func testEventSubHandoverWithBlockedCredentialLog(t *testing.T, event string, rejectBeforeReconnect bool) {
	t.Helper()
	// ctx ограничивает весь HTTPS и WSS обмен, cancel останавливает его перед закрытием фикстуры.
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	// fixture открывает изолированные WSS и Helix. Короткий интервал запускает проверку после подписки.
	fixture := newSocketTestFixture(t, ctx, core.DefaultChatLimits())
	fixture.adapter.validationInterval = 50 * time.Millisecond
	// writing закрывается при первом входе в выбранную запись, release разрешает завершить запись.
	writing := make(chan struct{})
	release := make(chan struct{})
	// markWriting закрывает writing один раз, даже если журнал получит повторную запись.
	markWriting := sync.OnceFunc(func() { close(writing) })
	// releaseLog открывает вывод при успехе и при раннем завершении теста.
	releaseLog := sync.OnceFunc(func() { close(release) })
	// eventMarker выбирает сообщение журнала об обмене HTTP или повторе проверки.
	eventMarker := []byte(fmt.Sprintf(`"msg":%q`, event))
	// writer принимает JSON в data и удерживает выбранную запись о проверке OAuth.
	writer := progressLogWriter(func(data []byte) (int, error) {
		if bytes.Contains(data, eventMarker) && bytes.Contains(data, []byte(`"operation":"oauth.validate"`)) && bytes.Contains(data, []byte(`"level":"DEBUG"`)) {
			if event == "chat_provider_request" && !bytes.Contains(data, []byte(`"http_status":503`)) {
				t.Error("Запись проверки OAuth не содержит фактический HTTP 503")
			}
			markWriting()
			<-release
		}
		return len(data), nil
	})
	fixture.adapter.logger = slog.New(slog.NewJSONHandler(writer, &slog.HandlerOptions{Level: slog.LevelDebug}))
	// oauth выполняет реальную проверку только в сценарии удержания записи об обмене HTTP.
	var oauth *Adapter
	if event == "chat_provider_request" {
		// Сервер проверяет запрос r и возвращает в w временный отказ на проверку токена.
		oauth = oauthTestAdapter(t, core.DefaultChatLimits(), func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/oauth2/validate" {
				t.Errorf("Проверка OAuth отправила запрос на неожиданный путь %s", r.URL.Path)
				w.WriteHeader(http.StatusNotFound)
				return
			}
			checkOAuthValidation(t, r, testAccessToken)
			writeTwitchResponse(t, w, http.StatusServiceUnavailable, `{"status":503,"message":"temporary validation failure"}`)
		})
		oauth.logger = fixture.adapter.logger
	}
	// overlaps считает временные допуски, request задаёт подписку и владельца полномочий.
	var overlaps atomic.Int32
	request := socketTestReadRequest(&overlaps)
	// overlapReleased получает сигнал после возврата допуска, acquireOverlap сохраняет фактический учёт фикстуры.
	overlapReleased := make(chan struct{})
	acquireOverlap := request.AcquireConnection
	// Обёртка получает допуск в acquireCtx и сообщает тесту о его возврате.
	request.AcquireConnection = func(acquireCtx context.Context) (func(), error) {
		// releaseOverlap освобождает допуск, err сообщает об отмене до его получения.
		releaseOverlap, err := acquireOverlap(acquireCtx)
		if err != nil {
			return nil, err
		}
		// Функция сообщает о возврате допуска после обновления счётчика фикстуры.
		return func() {
			releaseOverlap()
			close(overlapReleased)
		}, nil
	}
	// reject разрешает первый отказ. retryStarted показывает, что после отказа началась повторная проверка.
	reject := make(chan struct{})
	retryStarted := make(chan struct{})
	// checks выделяет первую проверку среди вызовов владельца полномочий.
	var checks atomic.Int32
	// Владелец ждёт разрешения первой проверки или отмены checkCtx. Первый вызов
	// получает отказ от локального OAuth, если он задан, либо возвращает ErrNotReady.
	// Следующие вызовы подтверждают исходные полномочия.
	request.RefreshCredentials = func(checkCtx context.Context) (core.ChatCredentials, error) {
		// count отличает первый отказ и первую повторную проверку от следующих успешных проверок.
		count := checks.Add(1)
		if count == 2 {
			close(retryStarted)
		}
		if count > 1 {
			return request.Credentials, nil
		}
		select {
		case <-reject:
			if oauth != nil {
				// err передаёт классификацию ответа 503 от настоящего адаптера OAuth.
				_, _, err := oauth.Refresh(checkCtx, request.Credentials)
				return core.ChatCredentials{}, err
			}
			return core.ChatCredentials{}, core.ErrNotReady
		case <-checkCtx.Done():
			return core.ChatCredentials{}, checkCtx.Err()
		}
	}
	// readCtx и stopRead позволяют остановить адаптер отдельно от сервера и увидеть клиентское закрытие сокета.
	readCtx, stopRead := context.WithCancel(ctx)
	// sink принимает кадры настоящего адаптера, finished сообщает об освобождении его соединений.
	sink, finished := startSocketTestRead(t, readCtx, fixture, request)
	// Функция прерывает чтение, освобождает журнал и подтверждает возврат адаптера даже при ранней ошибке.
	defer func() {
		stopRead()
		releaseLog()
		// cleanupCtx и stopCleanup дают отдельный срок для завершения после истечения срока сценария.
		cleanupCtx, stopCleanup := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer stopCleanup()
		// err подтверждает штатную отмену действующего чтения.
		if err := awaitTwitchSignal(t, cleanupCtx, finished); !t.Failed() && !errors.Is(err, context.Canceled) {
			t.Errorf("Чтение завершилось с ошибкой %v после подтверждённого переноса", err)
		}
	}()

	// firstSession и nextSession различают сокеты, subscriptionID связывает их с одной подпиской.
	const (
		firstSession   = "socket-before-oauth-retry"
		nextSession    = "socket-after-oauth-retry"
		subscriptionID = "subscription-oauth-retry"
	)
	// first содержит исходное соединение, call получает единственный запрос на создание подписки.
	first := awaitTwitchSignal(t, ctx, fixture.peers)
	first.welcome(t, ctx, firstSession, 10)
	call := awaitTwitchSignal(t, ctx, fixture.calls)
	if call.sessionID != firstSession {
		t.Fatalf("Helix получил ID сокета %q, ожидался %q", call.sessionID, firstSession)
	}
	sink.allowConnected.Store(true)
	call.acknowledge(firstSession, subscriptionID)
	sink.awaitState(t, ctx, core.ChatConnected)
	if rejectBeforeReconnect {
		close(reject)
		awaitTwitchSignal(t, ctx, writing)
	}
	first.send(t, ctx, fmt.Sprintf(`{"metadata":{"message_id":"move-during-oauth","message_type":"session_reconnect","message_timestamp":%q},"payload":{"session":{"id":%q,"status":"reconnecting","reconnect_url":%q}}}`,
		testTimestamp, firstSession, fixture.reconnectURL))
	// next должен принять выданный URL и дождаться серверного приветствия.
	var next socketTestPeer
	select {
	case next = <-fixture.peers:
	case <-ctx.Done():
		t.Fatal("Переход не открыл новый сокет при удержанном выводе OAuth")
	}
	if next.path != "/handover?session=a%2Bb%2Fc" || overlaps.Load() != 1 {
		t.Fatalf("Переход открыл путь %q с числом временных допусков %d", next.path, overlaps.Load())
	}
	select {
	case <-first.closed:
		t.Fatal("Старый сокет закрылся до приветствия нового")
	default:
	}
	if !rejectBeforeReconnect {
		close(reject)
		// Старт повтора подтверждает обработку отказа. Если журнал начал запись раньше,
		// writer уже удерживает её и тест всё равно проверяет доставку старого сообщения.
		select {
		case <-retryStarted:
		case <-writing:
		case <-ctx.Done():
			t.Fatal("Отказ OAuth остался без повтора и диагностической записи до приветствия нового сокета")
		}
		first.sendChat(t, ctx, firstSession, subscriptionID, testBroadcasterID, "before-welcome-after-oauth-refusal")
		select {
		// previous связывает доставленное сообщение с исходным сокетом до приветствия нового.
		case previous := <-sink.messages:
			if previous.ProviderMessageID != "before-welcome-after-oauth-refusal" {
				t.Fatalf("Старый сокет доставил другое сообщение после отказа OAuth: %+v", previous)
			}
		case <-ctx.Done():
			t.Fatal("Старый сокет не доставил сообщение после отказа OAuth до приветствия нового сокета")
		}
	}
	next.welcome(t, ctx, nextSession, 10)
	awaitTwitchSignal(t, ctx, first.closed)
	awaitTwitchSignal(t, ctx, overlapReleased)
	if !rejectBeforeReconnect {
		awaitTwitchSignal(t, ctx, writing)
	}
	if overlaps.Load() != 0 || len(fixture.calls) != 0 || len(sink.gaps) != 0 {
		t.Fatal("После приветствия остался временный допуск, появилась новая подписка или разрыв")
	}
	releaseLog()
	next.sendChat(t, ctx, nextSession, subscriptionID, testBroadcasterID, "after-oauth-retry")
	// message подтверждает доставку через новое соединение с прежней подпиской.
	message := awaitTwitchSignal(t, ctx, sink.messages)
	if message.ProviderMessageID != "after-oauth-retry" || len(fixture.calls) != 0 || len(sink.gaps) != 0 {
		t.Fatalf("Прежняя подписка не продолжилась без разрыва после переноса: %+v", message)
	}
	stopRead()
	awaitTwitchSignal(t, ctx, next.closed)
}

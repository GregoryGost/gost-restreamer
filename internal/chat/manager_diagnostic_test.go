package chat

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"testing"
	"time"

	"github.com/GregoryGost/gost-restreamer/internal/core"
)

// diagnosticRetryAfter задаёт задержку платформы длиннее любого разрешённого локального backoff в тесте.
const diagnosticRetryAfter = 40 * time.Millisecond

// diagnosticReaderFixture задаёт тихую подписку на границе Status и управляемый возврат ChatReadRetry.
type diagnosticReaderFixture struct {
	// provider выбирает маршрут Manager и действительные сохранённые полномочия.
	provider core.ChatProvider
	// failBeforeConfirmation оставляет первую попытку неподтверждённой до разрыва.
	failBeforeConfirmation bool
	// ready передаёт запрос после предусмотренного сценарием подтверждения живым Manager.
	ready chan core.ChatReadRequest
	// disconnect заставляет первую подписку завершиться временным отказом.
	disconnect chan struct{}
}

// Provider сообщает площадку, для которой Manager применяет правила допуска.
func (a *diagnosticReaderFixture) Provider() core.ChatProvider { return a.provider }

// Discover разрешает сохранённый канал в одну публичную беседу фикстуры.
func (*diagnosticReaderFixture) Discover(context.Context, core.ChatSource, core.ChatCredentials) (core.ChatDiscovery, error) {
	return core.ChatDiscovery{ChannelID: "12345", State: core.ChatConnecting}, nil
}

// Refresh подтверждает ещё действующие полномочия Twitch без изменения их ревизии.
func (*diagnosticReaderFixture) Refresh(context.Context, core.ChatCredentials) (*core.ChatCredentialBundle, bool, error) {
	return nil, false, nil
}

// Read передаёт два одинаковых подтверждения тихой подписки через настоящий sink.
// Неправильный токен должен быть отвергнут, первый разрыв передаёт задержку площадки.
// Второе чтение остаётся активным до завершения Manager.
func (a *diagnosticReaderFixture) Read(ctx context.Context, request core.ChatReadRequest, sink core.ChatAdapterSink) error {
	// stale отличается от действительного токена той же попытки.
	stale := request.Token
	stale[0] ^= 0xff
	// err проверяет отзыв допуска для подтверждения с чужим токеном.
	if err := sink.Status(ctx, stale, core.ChatConnected, core.ChatReasonNone); !errors.Is(err, core.ErrStale) {
		return core.ErrInvalid
	}
	if !a.failBeforeConfirmation || request.ResumeToken != "" {
		for range 2 {
			// err сообщает об отзыве точного допуска во время подтверждения.
			if err := sink.Status(ctx, request.Token, core.ChatConnected, core.ChatReasonNone); err != nil {
				return err
			}
		}
	}
	select {
	case a.ready <- request:
	case <-ctx.Done():
		return ctx.Err()
	}
	if request.ResumeToken != "" {
		<-ctx.Done()
		return ctx.Err()
	}
	select {
	case <-a.disconnect:
		return &core.ChatReadRetry{RetryAfter: diagnosticRetryAfter, Reason: core.ChatReasonNetwork, ResumeToken: "fixture-cursor"}
	case <-ctx.Done():
		return ctx.Err()
	}
}

// bindDiagnosticChatSource подготавливает сохранённый источник и его действительные полномочия
// для выбранной площадки. Все сетевые площадки в этом тесте заменяет диагностическая фикстура.
func bindDiagnosticChatSource(t *testing.T, ctx context.Context, fixture chatManagerTestFixture, provider core.ChatProvider) core.ChatSource {
	t.Helper()
	// source принадлежит выбранному медиавыходу, который тест затем переключит в PUBLISHING.
	source := fixture.sources[0]
	if provider == core.ChatYouTube {
		return source
	}
	if provider == core.ChatVKVideoLive {
		// account хранит действующий синтетический токен VK, чтобы сценарий начался с чтения.
		account := vkManagerSeedAccount(t, ctx, fixture, vkManagerIssue("fixture-vk-token"))
		return vkManagerBindSource(t, ctx, fixture, 0, account.Account.ID)
	}
	// account хранит синтетические полномочия Twitch, err сообщает об ошибке подготовки.
	account, err := fixture.service.CreateChatAccount(ctx, core.ChatAccount{Provider: core.ChatTwitch}, credentialTestBundle("fixture-twitch-token"), "fixture-twitch-write")
	chatTestOK(t, err)
	source.Provider, source.AccountID, source.ChannelHint = provider, account.Account.ID, ""
	source.Options, err = core.NewChatOptions(provider)
	chatTestOK(t, err)
	source, err = fixture.service.UpdateChatSource(ctx, source, source.Revision)
	chatTestOK(t, err)
	return source
}

// TestManagerLogsQuietReadRecovery проверяет последовательность записей Manager для каждой площадки.
// Подписка подтверждается без сообщений. Отказ и решение о повторе сохраняют идентификатор
// первой попытки, следующая получает новый. Первый успех после отказа отличается от восстановления.
func TestManagerLogsQuietReadRecovery(t *testing.T) {
	// provider выбирает сохранённые полномочия и путь чтения в Manager.
	for _, provider := range []core.ChatProvider{core.ChatYouTube, core.ChatTwitch, core.ChatVKVideoLive} {
		// scenario определяет порог журнала и наличие подтверждения до первого разрыва.
		for _, scenario := range []struct {
			// name различает последовательности, level определяет видимость подробностей.
			name  string
			level slog.Level
			// failBeforeConfirmation моделирует ошибку до успешной подписки.
			failBeforeConfirmation bool
		}{
			{"debug", slog.LevelDebug, false},
			{"info", slog.LevelInfo, false},
			{"failure_before_confirmation", slog.LevelDebug, true},
		} {
			// Подтест изолирует SQLite, Manager и JSON-журнал для выбранного сценария.
			t.Run(string(provider)+"/"+scenario.name, func(t *testing.T) {
				// ctx и cancel ограничивают время подтверждения двух физических попыток.
				ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
				defer cancel()
				// fixture содержит наблюдатели реального допуска, source задаёт ожидаемый аккаунт.
				fixture := newChatManagerTestFixture(t, ctx)
				source := bindDiagnosticChatSource(t, ctx, fixture, provider)
				// adapter удерживает тихие соединения, пока тест не сообщит о первом разрыве.
				adapter := &diagnosticReaderFixture{
					provider: provider, failBeforeConfirmation: scenario.failBeforeConfirmation,
					ready: make(chan core.ChatReadRequest), disconnect: make(chan struct{}),
				}
				// limits оставляет локальную задержку короче переданной площадкой нижней границы.
				limits := core.DefaultChatLimits()
				limits.ReconnectMinBackoff, limits.ReconnectMaxBackoff = time.Millisecond, 5*time.Millisecond
				// output читается только после присоединения всех горутин Manager.
				var output bytes.Buffer
				// logger использует настоящий обработчик JSON с выбранным порогом.
				logger := slog.New(slog.NewJSONHandler(&output, &slog.HandlerOptions{Level: scenario.level}))
				// manager применяет настоящий допуск, статус и расчёт повторов. err сообщает об отказе запуска.
				manager, err := NewWithLogger(ctx, fixture.service, fixture.store, limits, []core.ChatAdapterPort{adapter}, logger)
				chatTestOK(t, err)
				// closeManager прекращает чтение и дожидается журнала даже при ранней ошибке теста.
				closeManager := func() {
					// closing и stop ограничивают физическое завершение независимо от срока самого теста.
					closing, stop := context.WithTimeout(context.Background(), 3*time.Second)
					defer stop()
					chatTestOK(t, manager.Close(closing))
				}
				t.Cleanup(closeManager)

				chatTestOK(t, fixture.outputs[0].Observe(ctx, core.OutputObservation{State: core.OutputPublishing}))
				// first и restored представляют запросы до и после синтетического разрыва.
				first := chatTestReceive(t, ctx, adapter.ready)
				close(adapter.disconnect)
				restored := chatTestReceive(t, ctx, adapter.ready)
				if first.ResumeToken != "" || restored.ResumeToken != "fixture-cursor" || first.Token == restored.Token {
					t.Fatalf("Разрыв не возобновил ту же беседу с новой попыткой и прежним курсором")
				}
				// image подтверждает подключение источника без входящих сообщений для зрителей.
				image, err := manager.Snapshot(ctx, fixture.stream.ID)
				chatTestOK(t, err)
				if !chatTestHasState(image, source.ID, core.ChatConnected) || len(image.Messages) != 0 {
					t.Fatalf("Тихая подписка не подтверждена: статусы %v, сообщений %d", image.Statuses, len(image.Messages))
				}
				closeManager()
				assertDiagnosticReadRecords(t, &output, first, scenario.level, scenario.failBeforeConfirmation)
			})
		}
	}
}

// assertDiagnosticReadRecords сверяет порядок, уровень и корреляцию каждой записи чтения.
// failBeforeConfirmation ожидает отказ до подключения и первый успех на повторе.
// Записи прочих операций пропускаются после разбора JSON. Запись DEBUG при INFO считается ошибкой.
func assertDiagnosticReadRecords(t *testing.T, output *bytes.Buffer, request core.ChatReadRequest, level slog.Level, failBeforeConfirmation bool) {
	t.Helper()
	// failure и success различают первый успех, отказ до подписки и восстановление после разрыва.
	failure, success := "disconnected", "restored"
	if failBeforeConfirmation {
		failure, success = "failed", "connected"
	}
	// want задаёт публично наблюдаемые стадии чтения и выбранные для них уровни журнала.
	var want [][3]string
	if level == slog.LevelDebug {
		want = append(want, [3]string{"chat_read_attempt", "started", "DEBUG"})
	}
	if !failBeforeConfirmation {
		want = append(want, [3]string{"chat_subscription", "connected", "INFO"})
	}
	want = append(want, [3]string{"chat_read_attempt", failure, "WARN"}, [3]string{"chat_retry_scheduled", "", "INFO"})
	// firstAttemptCount отделяет стадии, которые должны иметь идентификатор первой попытки.
	firstAttemptCount := len(want)
	if level == slog.LevelDebug {
		want = append(want, [3]string{"chat_read_attempt", "started", "DEBUG"})
	}
	want = append(want, [3]string{"chat_subscription", success, "INFO"}, [3]string{"chat_read_attempt", "canceled", "INFO"})
	// records последовательно декодирует завершённый журнал без потери порядка событий.
	records := json.NewDecoder(output)
	// i считает записи чтения, failedID и restoredID связывают этапы разных попыток.
	var i int
	var failedID, restoredID string
	for records.More() {
		// got содержит поля очередной JSON-записи, err сообщает об ошибке декодирования.
		var got map[string]any
		if err := records.Decode(&got); err != nil {
			t.Fatal(err)
		}
		if level == slog.LevelInfo && got["level"] == "DEBUG" {
			t.Fatalf("Запись DEBUG попала в журнал с порогом INFO: %v", got)
		}
		if got["operation"] != "read" {
			continue
		}
		if i >= len(want) || got["msg"] != want[i][0] || got["level"] != want[i][2] ||
			(want[i][1] != "" && got["result"] != want[i][1]) {
			t.Fatalf("Неожиданная запись чтения на позиции %d: %v", i, got)
		}
		i++
		if got["component"] != "chat" || got["provider"] != string(request.Key.Provider) ||
			got["stream_id"] != string(request.StreamID) || got["session_id"] != string(request.Key.Session.SessionID) ||
			got["account_id"] != string(request.Key.AccountID) || got["channel_id"] != request.Key.ChannelID {
			t.Fatalf("Запись чтения потеряла идентификаторы источника: %v", got)
		}
		// id идентифицирует физическую попытку независимо от её стадии.
		id, _ := got["attempt_id"].(string)
		if id == "" {
			t.Fatalf("Запись чтения не содержит идентификатор попытки: %v", got)
		}
		// expectedId относится к первой попытке до решения о повторе включительно.
		expectedID := &failedID
		if i > firstAttemptCount {
			expectedID = &restoredID
		}
		if *expectedID == "" {
			*expectedID = id
		}
		if *expectedID != id {
			t.Fatalf("Запись чтения отнесена к другой попытке: %v", got)
		}
		switch got["msg"] {
		case "chat_retry_scheduled":
			if got["retry_kind"] != "backoff" || got["reason"] != string(core.ChatReasonNetwork) ||
				got["retry_delay_ms"] != float64(diagnosticRetryAfter.Milliseconds()) ||
				got["retry_after_ms"] != float64(diagnosticRetryAfter.Milliseconds()) {
				t.Fatalf("Журнал повтора потерял причину или приоритет задержки площадки: %v", got)
			}
		case "chat_read_attempt":
			if (got["result"] == failure && got["reason"] != string(core.ChatReasonNetwork)) ||
				(got["result"] == "canceled" && got["reason"] != "canceled") {
				t.Fatalf("Журнал чтения потерял причину завершения: %v", got)
			}
		}
	}
	if i != len(want) || failedID == restoredID {
		t.Fatalf("Получено %d записей вместо %d, идентификаторы попыток %q и %q", i, len(want), failedID, restoredID)
	}
}

// TestManagerLogsDiscoveryRetry проверяет, что Manager связывает временное ограничение
// обнаружения с рассчитанной задержкой и отличает его от отмены следующей попытки.
// Общий предел адаптера сохраняется отдельно от рекомендации HTTP Retry-After.
func TestManagerLogsDiscoveryRetry(t *testing.T) {
	// ctx и cancel ограничивают ожидание двух попыток, включая закрытие фикстуры.
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	// fixture содержит действующую публикацию, которую тест разрешит после запуска Manager.
	fixture := newChatManagerTestFixture(t, ctx)
	// adapter разделяет сигнал допуска и ответ YouTube для каждой попытки поиска.
	adapter := &youtubeDiscoveryLifecycleAdapter{searches: make(chan struct{}), discovered: make(chan core.ChatDiscovery)}
	// limits оставляет локальный backoff короче общего ограничения, полученного от адаптера.
	limits := core.DefaultChatLimits()
	limits.ReconnectMinBackoff, limits.ReconnectMaxBackoff = time.Millisecond, 5*time.Millisecond
	// output хранит общий журнал, logger скрывает обычные подробности поиска.
	var output bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&output, &slog.HandlerOptions{Level: slog.LevelInfo}))
	// manager применяет попытки к точному работающему выходу, err сообщает об отказе запуска.
	manager, err := NewWithLogger(ctx, fixture.service, fixture.store, limits, []core.ChatAdapterPort{adapter}, logger)
	chatTestOK(t, err)
	t.Cleanup(func() {
		// closing и stop ограничивают закрытие до освобождения принадлежащей тесту SQLite.
		closing, stop := context.WithTimeout(context.Background(), 3*time.Second)
		defer stop()
		chatTestOK(t, manager.Close(closing))
	})

	chatTestOK(t, fixture.outputs[0].Observe(ctx, core.OutputObservation{State: core.OutputPublishing}))
	chatTestReceive(t, ctx, adapter.searches)
	select {
	case adapter.discovered <- core.ChatDiscovery{State: core.ChatRetrying, Reason: core.ChatReasonQuota, RetryAfter: diagnosticRetryAfter}:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	chatTestReceive(t, ctx, adapter.searches)
	chatTestOK(t, manager.Close(ctx))

	// decoder разбирает фактический вывод. events сохраняет доступные на INFO записи обнаружения.
	decoder := json.NewDecoder(&output)
	var events []map[string]any
	for decoder.More() {
		// event содержит очередную строку JSON до отбора событий поиска.
		var event map[string]any
		// err сообщает об ошибке чтения строки журнала.
		if err := decoder.Decode(&event); err != nil {
			t.Fatal(err)
		}
		if event["operation"] == "discover" {
			events = append(events, event)
		}
	}
	if len(events) != 3 {
		t.Fatalf("Ожидались отказ по квоте, решение о повторе и отмена повторного поиска: %v", events)
	}
	// source связывает записи с исходной привязкой работающего выхода.
	source := fixture.sources[0]
	// event представляет отдельную стадию обнаружения, относящуюся к исходной привязке.
	for _, event := range events {
		if event["provider"] != "youtube" || event["stream_id"] != string(fixture.stream.ID) ||
			event["session_id"] != string(fixture.session.ID) || event["source_id"] != string(source.ID) ||
			event["account_id"] != string(source.AccountID) {
			t.Fatalf("Стадия обнаружения потеряла идентификаторы своего источника: %v", event)
		}
	}
	// rejected, scheduled и canceled отражают три последовательно наблюдаемых стадии поиска.
	rejected, scheduled, canceled := events[0], events[1], events[2]
	// firstID и secondID различают допущенные попытки до и после повтора.
	firstID, _ := rejected["attempt_id"].(string)
	secondID, _ := canceled["attempt_id"].(string)
	// hasHTTPRetry показывает, приписан ли общему ограничению отсутствующий HTTP-заголовок.
	_, hasHTTPRetry := scheduled["retry_after_ms"]
	if rejected["msg"] != "chat_discovery_result" || rejected["result"] != "retrying" || rejected["level"] != "WARN" ||
		rejected["reason"] != "quota" || scheduled["msg"] != "chat_retry_scheduled" || scheduled["level"] != "INFO" ||
		scheduled["retry_kind"] != "backoff" || scheduled["reason"] != "quota" || scheduled["attempt_id"] != firstID ||
		scheduled["retry_delay_ms"] != float64(diagnosticRetryAfter.Milliseconds()) ||
		scheduled["retry_floor_ms"] != float64(diagnosticRetryAfter.Milliseconds()) || hasHTTPRetry {
		t.Fatalf("Решение о поиске потеряло связь с причиной или сроком: %v, %v", rejected, scheduled)
	}
	if canceled["msg"] != "chat_discovery_result" || canceled["result"] != "canceled" || canceled["level"] != "INFO" ||
		canceled["reason"] != "canceled" || firstID == "" || secondID == "" || firstID == secondID {
		t.Fatalf("Отмена следующей попытки поиска неотличима от ограничения первой: %v, %v", rejected, canceled)
	}
}

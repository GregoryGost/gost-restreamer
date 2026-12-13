package chat

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/GregoryGost/gost-restreamer/internal/core"
)

// youtubeStartupAttempt фиксирует вид фактически начавшегося запроса и его время.
type youtubeStartupAttempt struct {
	// at задаёт время входа в адаптер по тем же виртуальным часам, что использует Manager.
	at time.Time
	// quick обозначает вызов отдельной операции стартового повтора.
	quick bool
}

// youtubeStartupAdapter подаёт независимые результаты общего поиска и проверок видео
// в настоящий Manager. Все ответы потребляются только при фактическом запросе.
type youtubeStartupAdapter struct {
	// managerYouTubeFixtureAdapter предоставляет callbacks подписки и канал проверки известного видео.
	managerYouTubeFixtureAdapter
	// attempts фиксирует все обращения к поиску в порядке поступления.
	attempts chan youtubeStartupAttempt
	// results передаёт ответ только уже начавшемуся поисковому запросу.
	results chan core.ChatDiscovery
}

// Discover передаёт Manager управляемый результат обычного поиска. ctx
// отзывается на стороне Manager. Конфигурация источника и ключ здесь синтетические.
func (a *youtubeStartupAdapter) Discover(ctx context.Context, _ core.ChatSource, _ core.ChatCredentials) (core.ChatDiscovery, error) {
	return a.search(ctx, false)
}

// RetryStartupSearch выдаёт ответ второго и следующих запросов по тому же
// источнику. ctx позволяет отменить поисковый вызов без ответа фикстуры.
func (a *youtubeStartupAdapter) RetryStartupSearch(ctx context.Context, _ core.ChatSource, _ core.ChatCredentials) (core.ChatDiscovery, error) {
	return a.search(ctx, true)
}

// search фиксирует фактическое время обычного или быстрого запроса. quick
// различает операции, ctx отменяет и уведомление, и ожидание ответа.
func (a *youtubeStartupAdapter) search(ctx context.Context, quick bool) (core.ChatDiscovery, error) {
	select {
	case a.attempts <- youtubeStartupAttempt{at: time.Now(), quick: quick}:
	case <-ctx.Done():
		return core.ChatDiscovery{}, ctx.Err()
	}
	select {
	// found получает следующий ответ Google из сценария.
	case found := <-a.results:
		return found, nil
	case <-ctx.Done():
		return core.ChatDiscovery{}, ctx.Err()
	}
}

// TestYouTubeManagerStartupSearches проверяет сроки поиска от первого пустого
// результата, переход в обычный темп, окно попыток, паузы Google и подключение чата найденного видео.
// t передаёт каждому сценарию отдельные часы, Manager и временную SQLite.
func TestYouTubeManagerStartupSearches(t *testing.T) {
	// name задаёт время появления видео или условие окончания стартового поиска.
	for _, name := range []string{
		"video appears during startup", "search returns to ordinary pace", "output stops during startup", "retry budget skips startup",
		"first empty result follows rejected candidates", "short rate limit preserves next slot", "longer rate limit skips a slot",
	} {
		t.Run(name, func(t *testing.T) {
			// Каждый подтест запускает собственную группу виртуальных часов.
			synctest.Test(t, func(t *testing.T) {
				// Подтест управляет ответами и наблюдает операции на границе реального Manager.
				// ctx и cancel ограничивают ожидание событий всеми стадиями обычного и быстрого поиска.
				ctx, cancel := context.WithTimeout(t.Context(), 20*time.Minute)
				defer cancel()
				// adapter раздельно управляет поисковыми запросами, videos.list и подпиской.
				adapter := &youtubeStartupAdapter{
					managerYouTubeFixtureAdapter: managerYouTubeFixtureAdapter{
						chatTestAdapter: chatTestAdapter{readers: make(chan chatTestReader, 2)},
						resolving:       make(chan string, 2), resolved: make(chan core.ChatDiscovery, 2),
					},
					attempts: make(chan youtubeStartupAttempt, 8), results: make(chan core.ChatDiscovery, 1),
				}
				// limits задаёт окно попыток. Для проверки исчерпания хватает первого поиска.
				limits := core.DefaultChatLimits()
				limits.ReconnectMinBackoff, limits.ReconnectMaxBackoff = time.Millisecond, 5*time.Millisecond
				if name == "retry budget skips startup" {
					limits.ReconnectAttempts = 1
				}
				// fixture публикует выход с настоящим владельцем, manager запускает обнаружение по его наблюдению.
				fixture, manager := startYouTubeStartupManagerFixture(t, ctx, adapter, limits)
				if chatTestReceive(t, ctx, adapter.attempts).quick {
					t.Fatal("Первый поиск был быстрым повтором")
				}
				// ordinaryPace воспроизводит базовый срок, который адаптер сообщает без запрета Google.
				const ordinaryPace = 14*time.Minute + 24*time.Second
				// empty представляет успешный, полный и пустой ответ поиска.
				empty := core.ChatDiscovery{
					State: core.ChatDiscovering, Reason: core.ChatReasonNoBroadcast, SearchEmpty: true,
					RetryAfter: ordinaryPace,
				}
				if name == "first empty result follows rejected candidates" {
					// Первый проход нашёл ID, но videos.list отверг все варианты. Серия ждёт пустой выдачи поиска.
					adapter.results <- core.ChatDiscovery{State: core.ChatDiscovering, Reason: core.ChatReasonNoBroadcast, RetryAfter: ordinaryPace}
					synctest.Wait()
					assertYouTubeStartupAttempt(t, adapter, time.Now().Add(ordinaryPace), false)
				}
				// emptyAt отсчитывает паузы от первого подтверждённого пустого результата.
				// Виртуальная задержка отделяет начало запроса от времени получения ответа.
				time.Sleep(250 * time.Millisecond)
				emptyAt := time.Now()
				adapter.results <- empty
				synctest.Wait()
				if name == "output stops during startup" {
					chatTestOK(t, fixture.parent.Close(ctx))
					synctest.Wait()
					// Виртуальные часы проходят все сроки, пока отзыв запрещает новый запрос.
					time.Sleep(16 * time.Minute)
					synctest.Wait()
					if len(adapter.attempts) != 0 || len(adapter.resolving) != 0 || len(adapter.readers) != 0 {
						t.Fatal("Остановленная сессия продолжила обнаружение или чтение чата")
					}
					return
				}
				if name == "retry budget skips startup" {
					assertYouTubeStartupAttempt(t, adapter, emptyAt.Add(ordinaryPace), false)
					return
				}
				if name == "short rate limit preserves next slot" || name == "longer rate limit skips a slot" {
					// pause действует после первой быстрой попытки. next задаёт первый допустимый срок серии.
					pause, next := 4*time.Second, 30*time.Second
					if name == "longer rate limit skips a slot" {
						pause, next = 25*time.Second, time.Minute
					}
					assertYouTubeStartupAttempt(t, adapter, emptyAt.Add(10*time.Second), true)
					adapter.results <- core.ChatDiscovery{
						State: core.ChatRetrying, Reason: core.ChatReasonQuota, RetryAfter: ordinaryPace, StartupRetryAfter: pause,
					}
					synctest.Wait()
					assertYouTubeStartupAttempt(t, adapter, emptyAt.Add(next), true)
					assertYouTubeDiscoveredChat(t, ctx, adapter, fixture, manager)
					return
				}

				// elapsed задаёт абсолютный срок очередного запроса относительно первой пустой выдачи.
				for _, elapsed := range []time.Duration{10 * time.Second, 30 * time.Second, time.Minute} {
					assertYouTubeStartupAttempt(t, adapter, emptyAt.Add(elapsed), true)
					if name == "video appears during startup" || name == "first empty result follows rejected candidates" {
						assertYouTubeDiscoveredChat(t, ctx, adapter, fixture, manager)
						return
					}
					adapter.results <- empty
					synctest.Wait()
				}
				assertYouTubeStartupAttempt(t, adapter, emptyAt.Add(time.Minute+ordinaryPace), false)
			})
		})
	}
}

// startYouTubeStartupManagerFixture запускает реальный Manager с переданными limits
// и временной SQLite. ctx действует при запуске и публикации выхода. t владеет
// остановкой Manager перед закрытием хранилища.
func startYouTubeStartupManagerFixture(t *testing.T, ctx context.Context, adapter core.ChatAdapterPort, limits core.ChatLimits) (chatManagerTestFixture, *Manager) {
	t.Helper()
	// fixture предоставляет уже созданную сессию и готовые к публикации выходы.
	fixture := newChatManagerTestFixture(t, ctx)
	// manager принимает подтверждения выхода, err сообщает об отказе инициализации.
	manager, err := New(ctx, fixture.service, fixture.store, limits, []core.ChatAdapterPort{adapter})
	chatTestOK(t, err)
	t.Cleanup(func() {
		// Очистка останавливает обнаружение независимо от срока основной части теста.
		// closeCtx и cancel ограничивают ожидание освобождения ресурсов.
		closeCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		chatTestOK(t, manager.Close(closeCtx))
	})
	chatTestOK(t, fixture.outputs[0].Observe(ctx, core.OutputObservation{State: core.OutputPublishing}))
	return fixture, manager
}

// assertYouTubeStartupAttempt двигает виртуальные часы к сроку at и проверяет
// фактический тип quick и время вызова адаптера. t прекращает сценарий при лишнем или пропущенном запросе.
func assertYouTubeStartupAttempt(t *testing.T, adapter *youtubeStartupAdapter, at time.Time, quick bool) {
	t.Helper()
	// Виртуальные часы сразу переходят к граничному моменту, когда Manager ждёт таймер.
	time.Sleep(time.Until(at))
	synctest.Wait()
	select {
	// attempt содержит наблюдение адаптера независимо от таймеров Manager.
	case attempt := <-adapter.attempts:
		if attempt.quick != quick || !attempt.at.Equal(at) {
			t.Fatalf("Неверный вид или срок запроса: быстрый=%t, отклонение=%s, ожидался быстрый=%t", attempt.quick, attempt.at.Sub(at), quick)
		}
	default:
		t.Fatalf("Запрос не начался в срок, ожидался быстрый=%t", quick)
	}
}

// assertYouTubeDiscoveredChat подтверждает появление одного видео в быстром поиске,
// затем разрешает videos.list открыть чат и проверяет публичный снимок Manager.
// ctx ограничивает ожидание, fixture задаёт исходный источник, t сообщает о расхождении.
func assertYouTubeDiscoveredChat(t *testing.T, ctx context.Context, adapter *youtubeStartupAdapter, fixture chatManagerTestFixture, manager *Manager) {
	t.Helper()
	// videoID и channelID различают найденное видео и позднее подтверждённый чат.
	const videoID, channelID = "appearing-video", "confirmed-chat"
	adapter.results <- core.ChatDiscovery{
		State: core.ChatWaitingChat, Reason: core.ChatReasonUnavailable,
		Broadcasts: []core.ChatBroadcast{{VideoID: videoID}},
	}
	if chatTestReceive(t, ctx, adapter.resolving) != videoID || len(adapter.attempts) != 0 || len(adapter.readers) != 0 {
		t.Fatal("Обнаруженное видео не было закреплено для точной перепроверки")
	}
	adapter.resolved <- core.ChatDiscovery{Broadcasts: []core.ChatBroadcast{{VideoID: videoID, ChannelID: channelID}}}
	// reader содержит запрос подписки, открытой после подтверждения чата.
	reader := chatTestReceive(t, ctx, adapter.readers)
	if reader.request.Key.ChannelID != channelID {
		t.Fatalf("Подписка открыта для другого чата: %q", reader.request.Key.ChannelID)
	}
	waitChatTestSnapshot(t, ctx, manager, fixture.stream.ID, func(snapshot core.ChatSnapshot) bool {
		// Предикат наблюдает подключение исходного источника в тракте Dashboard.
		return chatTestHasState(snapshot, fixture.sources[0].ID, core.ChatConnected)
	})
}

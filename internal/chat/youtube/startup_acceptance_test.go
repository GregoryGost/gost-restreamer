package youtube

import (
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GregoryGost/gost-restreamer/internal/core"
)

// TestYouTubeStartupSearchSharesPageBudget проверяет расход двух последних
// страниц при быстром повторе и отказ до тихоокеанской полуночи. t владеет
// локальным HTTPS-сервером и одним проектом YouTube с двумя синтетическими ключами.
func TestYouTubeStartupSearchSharesPageBudget(t *testing.T) {
	// adapter учитывает страницы обоих ключей в одном проекте.
	adapter := newYouTubeFixture(t, core.DefaultChatLimits())
	// midnight и now задают проверяемые границы обычного тихоокеанского дня в UTC.
	midnight := time.Date(2026, 11, 4, 8, 0, 0, 0, time.UTC)
	now := midnight.Add(-24 * time.Hour)
	adapter.now = func() time.Time { return now } // Часы читает только вызывающая горутина адаптера.
	// source и access выполняют первые обычные вызовы под одним ключом.
	source, access := fixtureYouTubeAccess(fixtureChannelID, fixtureAPIKey)
	// startupKey проверяет общий бюджет на запросах второго синтетического аккаунта.
	const startupKey = "fixture-startup-google-key"
	// startup и startupAccess задают независимый источник и его полномочия для серии.
	startup, startupAccess := fixtureYouTubeAccess("UCstartup-fixture", startupKey)
	startup.ID, startup.AccountID, startupAccess.AccountID = "startup", "startup-account", "startup-account"
	// pages считает запросы, фактически принятые локальным сервером.
	var pages atomic.Int32
	useRESTFixture(t, adapter, func(w http.ResponseWriter, r *http.Request) {
		// Обработчик имитирует многостраничный быстрый поиск, для которого не хватит квоты.
		// number задаёт порядковый номер обращения по обоим ключам.
		number := pages.Add(1)
		if number <= 97 {
			checkFixtureGET(t, r, "search", fixtureAPIKey)
		} else {
			checkFixtureGET(t, r, "search", startupKey)
		}
		switch number {
		case 99:
			writeFixtureJSON(t, w, http.StatusOK, fixtureSearchPage(t, "second", fixtureVideoID))
		case 100:
			if r.URL.Query().Get("pageToken") != "second" {
				t.Error("Вторая страница быстрого поиска получила неверный токен")
			}
			writeFixtureJSON(t, w, http.StatusOK, fixtureSearchPage(t, "third"))
		default:
			writeFixtureJSON(t, w, http.StatusOK, fixtureSearchPage(t, ""))
		}
	})
	// pace задаёт обычные 14 минут 24 секунды между одностраничными проходами.
	const pace = 14*time.Minute + 24*time.Second
	// page отмечает ожидаемый номер запроса при заполнении большей части суточной квоты.
	for page := range 97 {
		// result и err проверяют, что каждая ступень подготовки сама была полным поиском.
		result, err := adapter.Discover(t.Context(), source, access)
		if err != nil || !result.SearchEmpty || int(pages.Load()) != page+1 {
			t.Fatalf("Не удалось учесть запрос %d: результат %v, ошибка %v", page+1, result, err)
		}
		now = now.Add(pace)
	}
	// result и err проверяют, что первый запрос второго источника был успешно завершён и пуст.
	result, err := adapter.Discover(t.Context(), startup, startupAccess)
	if err != nil || !result.SearchEmpty || pages.Load() != 98 {
		t.Fatalf("Не получена первая пустая выдача: результат %v, ошибка %v", result, err)
	}
	now = now.Add(10 * time.Second)
	result, err = adapter.RetryStartupSearch(t.Context(), startup, startupAccess)
	if err != nil || result.State != core.ChatRetrying || result.Reason != core.ChatReasonQuota || result.RetryAfter != midnight.Sub(now) ||
		result.SearchEmpty || len(result.Broadcasts) != 0 || pages.Load() != 100 {
		t.Fatalf("Незавершённый поиск вышел за пределы квоты или опубликовал частичную выдачу: результат %v, ошибка %v, запросов %d", result, err, pages.Load())
	}
	now = midnight.Add(-time.Nanosecond)
	result, err = adapter.RetryStartupSearch(t.Context(), startup, startupAccess)
	if err != nil || result.Reason != core.ChatReasonQuota || result.RetryAfter != time.Nanosecond || pages.Load() != 100 {
		t.Fatalf("Быстрый поиск получил новую страницу до тихоокеанской полуночи: результат %v, ошибка %v, запросов %d", result, err, pages.Load())
	}
	now = midnight
	result, err = adapter.Discover(t.Context(), startup, startupAccess)
	if err != nil || !result.SearchEmpty || pages.Load() != 101 {
		t.Fatalf("В полночь суточный бюджет не восстановился: результат %v, ошибка %v, запросов %d", result, err, pages.Load())
	}
}

// TestYouTubeStartupSearchPreservesProviderWait проверяет, что быстрая попытка
// учитывает ранее полученный общий запрет Google. t получает результат и число запросов.
func TestYouTubeStartupSearchPreservesProviderWait(t *testing.T) {
	// adapter управляет квотой проекта, now задаёт момент для Retry-After.
	adapter := newYouTubeFixture(t, core.DefaultChatLimits())
	now := time.Date(2026, 11, 3, 18, 0, 0, 0, time.UTC)
	adapter.now = func() time.Time { return now } // Часы читает только вызывающая горутина адаптера.
	// source и access задают допустимые полномочия поиска.
	source, access := fixtureYouTubeAccess(fixtureChannelID, fixtureAPIKey)
	// pages считает поисковые запросы до и после запрета Google.
	var pages atomic.Int32
	useRESTFixture(t, adapter, func(w http.ResponseWriter, r *http.Request) {
		// Обработчик отвечает пустой выдачей, затем сообщает общий запрет на 120 секунд.
		checkFixtureGET(t, r, "search", fixtureAPIKey)
		if pages.Add(1) == 1 {
			writeFixtureJSON(t, w, http.StatusOK, fixtureSearchPage(t, ""))
			return
		}
		w.Header().Set("Retry-After", "120")
		writeFixtureJSON(t, w, http.StatusTooManyRequests, `{"error":{"errors":[{"reason":"servingLimitExceeded"}]}}`)
	})
	// result и err отделяют первую успешную выдачу, отказ Google и следующий локальный отказ.
	result, err := adapter.Discover(t.Context(), source, access)
	if err != nil || !result.SearchEmpty || pages.Load() != 1 {
		t.Fatalf("Не получена первая пустая выдача: результат %v, ошибка %v", result, err)
	}
	now = now.Add(10 * time.Second)
	result, err = adapter.RetryStartupSearch(t.Context(), source, access)
	if err != nil || result.SearchEmpty || result.Reason != core.ChatReasonQuota || result.RetryAfter < 120*time.Second ||
		result.StartupRetryAfter != 120*time.Second || pages.Load() != 2 {
		t.Fatalf("Быстрый поиск потерял запрет Google: результат %v, ошибка %v, запросов %d", result, err, pages.Load())
	}
	now = now.Add(20 * time.Second)
	result, err = adapter.RetryStartupSearch(t.Context(), source, access)
	if err != nil || result.SearchEmpty || result.Reason != core.ChatReasonQuota || result.RetryAfter < 100*time.Second ||
		result.StartupRetryAfter != 100*time.Second || pages.Load() != 2 {
		t.Fatalf("Следующая быстрая попытка обошла запрет Google: результат %v, ошибка %v, запросов %d", result, err, pages.Load())
	}
}

// TestYouTubeStartupSearchResumesOrdinaryPace проверяет общий темп после серии
// по времени запросов локального HTTPS-сервера. t сообщает о потере или накоплении задержки.
func TestYouTubeStartupSearchResumesOrdinaryPace(t *testing.T) {
	// adapter использует штатный допуск, start и now отсчитывают сроки поиска внутри суток.
	adapter := newYouTubeFixture(t, core.DefaultChatLimits())
	start := time.Date(2026, 11, 3, 18, 0, 0, 0, time.UTC)
	now := start
	adapter.now = func() time.Time { return now } // Часы читает только вызывающая горутина адаптера.
	// source и access задают запрашиваемый канал и синтетический ключ.
	source, access := fixtureYouTubeAccess(fixtureChannelID, fixtureAPIKey)
	// pages считает фактические обращения после каждого сдвига часов.
	var pages atomic.Int32
	useRESTFixture(t, adapter, func(w http.ResponseWriter, r *http.Request) {
		// Обработчик возвращает один полный пустой ответ на каждый допущенный запрос.
		pages.Add(1)
		checkFixtureGET(t, r, "search", fixtureAPIKey)
		writeFixtureJSON(t, w, http.StatusOK, fixtureSearchPage(t, ""))
	})
	// result и err подтверждают каждый наблюдаемый исход и паузу после серии.
	result, err := adapter.Discover(t.Context(), source, access)
	if err != nil || !result.SearchEmpty || pages.Load() != 1 {
		t.Fatalf("Не получена первая пустая выдача: результат %v, ошибка %v", result, err)
	}
	// index считает повторы, offset задаёт срок относительно первой пустой выдачи.
	for index, offset := range []time.Duration{10 * time.Second, 30 * time.Second, time.Minute} {
		now = start.Add(offset)
		result, err = adapter.RetryStartupSearch(t.Context(), source, access)
		if err != nil || !result.SearchEmpty || int(pages.Load()) != index+2 {
			t.Fatalf("Быстрый поиск не был допущен через %s: результат %v, ошибка %v, запросов %d", offset, result, err, pages.Load())
		}
	}
	// nextOrdinary задаёт следующий обычный поиск через 14 минут 24 секунды после последнего быстрого.
	nextOrdinary := now.Add(14*time.Minute + 24*time.Second)
	now = nextOrdinary.Add(-time.Nanosecond)
	result, err = adapter.Discover(t.Context(), source, access)
	if err != nil || result.SearchEmpty || result.Reason != core.ChatReasonQuota || result.RetryAfter != time.Nanosecond || pages.Load() != 4 {
		t.Fatalf("Обычный темп не привязан к последней быстрой попытке: результат %v, ошибка %v, запросов %d", result, err, pages.Load())
	}
	now = nextOrdinary
	result, err = adapter.Discover(t.Context(), source, access)
	if err != nil || !result.SearchEmpty || pages.Load() != 5 {
		t.Fatalf("Обычный поиск пропустил свой срок: результат %v, ошибка %v, запросов %d", result, err, pages.Load())
	}
}

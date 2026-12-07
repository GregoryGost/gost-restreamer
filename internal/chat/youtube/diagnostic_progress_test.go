package youtube

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"testing"
	"time"

	"github.com/GregoryGost/gost-restreamer/internal/core"
)

// progressLogWriter передаёт запись реального JSON-обработчика сценарию теста.
type progressLogWriter func([]byte) (int, error)

// Write передаёт полный JSON data проверке порядка и возвращает её результат.
func (write progressLogWriter) Write(data []byte) (int, error) { return write(data) }

// TestDiscoverLoadsVideosWhileSearchLogWriteIsBlocked проверяет, что поиск успевает
// запросить данные видео у локального HTTPS-сервера до завершения записи search.list.
func TestDiscoverLoadsVideosWhileSearchLogWriteIsBlocked(t *testing.T) {
	// ctx ограничивает весь проход обнаружения, cancel останавливает оставшийся HTTP-вызов.
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	// adapter выполняет настоящие HTTPS-вызовы, source и access задают синтетический канал и ключ.
	adapter := newYouTubeFixture(t, core.DefaultChatLimits())
	source, access := fixtureYouTubeAccess(fixtureChannelID, fixtureAPIKey)
	// writing сигнализирует о начале записи DEBUG, release освобождает её после запроса видео.
	writing := make(chan struct{}, 1)
	release := make(chan struct{})
	// videosRequested получает ID видео из реально доставленного запроса.
	videosRequested := make(chan string, 1)
	// Обработчик возвращает один индексированный эфир и независимо подтверждает его метаданные.
	useRESTFixture(t, adapter, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/youtube/v3/search":
			checkFixtureGET(t, r, "search", fixtureAPIKey)
			if r.URL.Query().Get("channelId") != fixtureChannelID {
				t.Error("Запрос поиска указал другой канал")
			}
			writeFixtureJSON(t, w, http.StatusOK, fixtureSearchPage(t, "", fixtureVideoID))
		case "/youtube/v3/videos":
			checkFixtureGET(t, r, "videos", fixtureAPIKey)
			checkDiscoveryParts(t, r)
			select {
			case videosRequested <- r.URL.Query().Get("id"):
			default:
				t.Error("Обнаружение повторно запросило данные одного видео")
			}
			writeFixtureJSON(t, w, http.StatusOK, fixtureJSON(t, map[string]any{
				"items": []any{fixtureVideo(fixtureVideoID, fixtureChannelID, fixtureChatID, "public", "live", "")},
			}))
		default:
			t.Errorf("Неожиданный путь YouTube %q", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	})
	// write удерживает только запись поиска. Запись ответа videos.list сама задержку не добавляет.
	write := progressLogWriter(func(data []byte) (int, error) {
		if bytes.Contains(data, []byte(`"operation":"search.list"`)) && bytes.Contains(data, []byte(`"level":"DEBUG"`)) {
			select {
			case writing <- struct{}{}:
			default:
			}
			<-release
		}
		return len(data), nil
	})
	adapter.logger = slog.New(slog.NewJSONHandler(write, &slog.HandlerOptions{Level: slog.LevelDebug}))

	// found и discoverErr читаются только после закрытия finished, когда обнаружение завершилось.
	var found core.ChatDiscovery
	var discoverErr error
	// finished сообщает о возврате адаптера, включая все его прямые записи журнала.
	finished := make(chan struct{})
	// Горутина запускает поиск, пока тест проверяет HTTPS и управляет скоростью записи.
	go func() {
		defer close(finished)
		found, discoverErr = adapter.Discover(ctx, source, access)
	}()
	// Освобождает заблокированный вывод при любом исходе и дожидается возврата адаптера.
	defer func() {
		if t.Failed() {
			cancel()
		}
		close(release)
		<-finished
		if !t.Failed() && (discoverErr != nil || len(found.Broadcasts) != 1 ||
			found.Broadcasts[0].VideoID != fixtureVideoID || found.Broadcasts[0].ChannelID != fixtureChatID) {
			t.Errorf("Обнаружение не вернуло проверенный эфир: %+v, %v", found, discoverErr)
		}
	}()

	select {
	case <-writing:
	case <-ctx.Done():
		t.Fatal("Отсутствует запись DEBUG для search.list")
	}
	select {
	// id содержит точный идентификатор, запрошенный после ответа поиска.
	case id := <-videosRequested:
		if id != fixtureVideoID {
			t.Fatalf("videos.list запросил %q, ожидался %q", id, fixtureVideoID)
		}
	case <-ctx.Done():
		t.Fatal("Запись DEBUG для search.list задержала запрос videos.list")
	}
}

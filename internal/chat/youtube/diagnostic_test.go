package youtube

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GregoryGost/gost-restreamer/internal/core"
)

// TestDiscoverLogsDifferentUpstreamOutcomes сверяет пустой поиск, обрыв HTTP без ответа,
// исчерпанную квоту Google и последующий отказ локального допуска без нового запроса.
func TestDiscoverLogsDifferentUpstreamOutcomes(t *testing.T) {
	// emptyBody и quotaBody содержат точные тела ответов TLS-фикстуры, включая пробелы.
	const emptyBody = `{ "items":[] }`
	const quotaBody = `{ "error":{"errors":[{"reason":"quotaExceeded"}],"message":"synthetic quota"} }`
	// dailyDelay задаёт оставшиеся 12 часов до сброса дневной квоты в миллисекундах.
	const dailyDelay = float64(43_200_000)
	// now задаёт четыре часа дня по тихоокеанскому зимнему времени. Квота сбросится через 12 часов.
	now := time.Date(2026, 11, 3, 20, 0, 0, 0, time.UTC)
	// tc связывает сценарий TLS с наблюдаемым состоянием обнаружения и записью журнала.
	for _, tc := range []struct {
		// name называет сценарий, status задаёт HTTP-код или обрыв до ответа.
		name   string
		status int
		// body содержит отправляемый JSON, result и reason описывают наблюдаемый исход.
		body   string
		result string
		reason core.ChatReason
		// retryHeader задаёт исходный заголовок, retryMillis хранит ожидаемое число или nil при отсутствии значения.
		retryHeader string
		retryMillis any
	}{
		{"empty", http.StatusOK, emptyBody, "empty", core.ChatReasonNoBroadcast, "", nil},
		{"transport", 0, "", "transport_error", core.ChatReasonNetwork, "", nil},
		{"quota", http.StatusForbidden, quotaBody, "rejected", core.ChatReasonQuota, "37", float64(37_000)},
		{"quota_with_zero_retry_after", http.StatusForbidden, quotaBody, "rejected", core.ChatReasonQuota, "0", float64(0)},
		{"quota_with_invalid_retry_after", http.StatusForbidden, quotaBody, "rejected", core.ChatReasonQuota, "invalid", nil},
	} {
		// Подтест изолирует счётчики квоты и выполняет не более одного запроса поиска.
		t.Run(tc.name, func(t *testing.T) {
			// adapter выполняет настоящие HTTPS-вызовы, output сохраняет их JSON-записи.
			adapter := newYouTubeFixture(t, core.DefaultChatLimits())
			var output bytes.Buffer
			adapter.logger = slog.New(slog.NewJSONHandler(&output, &slog.HandlerOptions{Level: slog.LevelDebug}))
			// Часы сохраняют одинаковые границы расчёта между ответом и повтором.
			adapter.now = func() time.Time { return now }
			// source и access задают синтетический канал и ключ запроса. calls считает фактическую сеть.
			source, access := fixtureYouTubeAccess(fixtureChannelID, fixtureAPIKey)
			var calls atomic.Int32
			// Обработчик либо возвращает ответ с контролируемой квотой, либо закрывает TLS без HTTP-ответа.
			useRESTFixture(t, adapter, func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				checkFixtureGET(t, r, "search", fixtureAPIKey)
				if tc.status == 0 {
					// conn и err подтверждают возможность оборвать именно это соединение.
					conn, _, err := http.NewResponseController(w).Hijack()
					if err != nil {
						t.Error(err)
						return
					}
					// err сообщает об отказе физического закрытия захваченного соединения.
					if err := conn.Close(); err != nil {
						t.Error(err)
					}
					return
				}
				if tc.retryHeader != "" {
					w.Header().Set("Retry-After", tc.retryHeader)
				}
				writeFixtureJSON(t, w, tc.status, tc.body)
			})

			// found отражает безопасный исход поиска, err отдельно сообщает об отмене.
			found, err := adapter.Discover(t.Context(), source, access)
			if err != nil || found.Reason != tc.reason || len(found.Broadcasts) != 0 {
				t.Fatalf("Неожиданный исход обнаружения: %+v, %v", found, err)
			}
			if tc.status == http.StatusForbidden {
				if found.RetryAfter != 12*time.Hour {
					t.Fatalf("Обнаружение не передало действующий суточный срок: %+v", found)
				}
				found, err = adapter.Discover(t.Context(), source, access)
				if err != nil || found.Reason != core.ChatReasonQuota || found.RetryAfter != 12*time.Hour {
					t.Fatalf("Локальный запрет не сохранил суточное ограничение Google: %+v, %v", found, err)
				}
			}
			if calls.Load() != 1 {
				t.Fatalf("Сервер получил %d запросов поиска вместо одного", calls.Load())
			}

			// records читает запись фактического запроса, event раскрывает её поля для проверки.
			records := json.NewDecoder(&output)
			var event map[string]any
			// err сообщает об отсутствии или повреждении диагностической записи.
			if err := records.Decode(&event); err != nil {
				t.Fatal(err)
			}
			if event["msg"] != "chat_provider_request" || event["level"] != "DEBUG" || event["provider"] != "youtube" ||
				event["operation"] != "search.list" || event["result"] != tc.result || event["reason"] != string(tc.reason) {
				t.Fatalf("Журнал не различает наблюдаемый исход запроса: %v", event)
			}
			// duration измеряет прошедшие миллисекунды, request содержит переданные параметры и ключ.
			duration, _ := event["duration_ms"].(float64)
			request := youtubeLogObject(t, event, "request")
			// endpoint и parseErr позволяют сверить полный URL запроса с фактическим каналом.
			endpoint, parseErr := url.Parse(youtubeLogString(t, request, "url"))
			if duration <= 0 || parseErr != nil || request["method"] != "GET" || endpoint.Query().Get("channelId") != fixtureChannelID {
				t.Fatalf("В журнале потеряны длительность или параметры поиска: %v", event)
			}
			// headers сохраняет синтетический API Key как переданное множество значений заголовка.
			headers := youtubeLogObject(t, request, "headers")
			// key и ok подтверждают, что весь синтетический ключ записан в исходной форме.
			key, ok := headers["X-Goog-Api-Key"].([]any)
			if !ok || len(key) != 1 || key[0] != fixtureAPIKey {
				t.Fatalf("Журнал не сохранил полный ключ запроса: %v", headers)
			}
			if tc.status == 0 {
				if event["http_status"] != nil || event["response"] != nil || youtubeLogString(t, event, "error") == "" {
					t.Fatalf("Разрыв без ответа получил код HTTP или потерял ошибку: %v", event)
				}
			} else if event["http_status"] != float64(tc.status) || youtubeLogObject(t, event, "response")["body"] != tc.body {
				t.Fatalf("Журнал не сохранил точный код или тело ответа: %v", event)
			}
			// loggedRetry и hasRetry различают отсутствие числового поля и явно переданный ноль.
			loggedRetry, hasRetry := event["retry_after_ms"]
			if hasRetry != (tc.retryMillis != nil) || loggedRetry != tc.retryMillis {
				t.Fatalf("Число Retry-After не соответствует заголовку %q: %v", tc.retryHeader, event)
			}
			if tc.status == http.StatusForbidden {
				// responseHeaders содержит исходные заголовки ответа до любых расчётов Manager.
				responseHeaders := youtubeLogObject(t, youtubeLogObject(t, event, "response"), "headers")
				// rawRetry и ok подтверждают исходное значение заголовка как массив JSON.
				rawRetry, ok := responseHeaders["Retry-After"].([]any)
				if !ok || len(rawRetry) != 1 || rawRetry[0] != tc.retryHeader {
					t.Fatalf("В журнале потерян исходный заголовок Retry-After: %v", responseHeaders)
				}
				if event["quota_scope"] != "google" || event["quota_kind"] != "daily" ||
					event["quota_delay_ms"] != dailyDelay || event["local_quota_delay_ms"] != nil {
					t.Fatalf("Запись квоты потеряла внешний источник или срок: %v", event)
				}
				// skip содержит отдельное локальное решение с тем же сроком и без входящего HTTP-кода.
				var skip map[string]any
				// err сообщает о повреждении или потере события локального допуска.
				if err := records.Decode(&skip); err != nil {
					t.Fatal(err)
				}
				// hasUpstreamRetry показывает ошибочную атрибуцию заголовка локально отклонённому запросу.
				_, hasUpstreamRetry := skip["retry_after_ms"]
				if skip["msg"] != "chat_provider_request_skipped" || skip["operation"] != "search.list" ||
					skip["result"] != "skipped" || skip["quota_scope"] != "local" ||
					skip["local_quota_delay_ms"] != dailyDelay || hasUpstreamRetry || skip["quota_delay_ms"] != nil ||
					skip["request"] != nil || skip["response"] != nil || skip["http_status"] != nil {
					t.Fatalf("Отказ локального допуска не отличим от сетевого вызова: %v", skip)
				}
			} else if event["quota_delay_ms"] != nil || event["local_quota_delay_ms"] != nil {
				t.Fatalf("Обычный исход поиска ошибочно получил срок квоты Google: %v", event)
			}
			if records.More() {
				t.Fatal("Журнал содержит лишний запрос поиска")
			}
		})
	}
}

// youtubeLogObject возвращает обязательную вложенную группу JSON или сообщает о нарушении схемы.
func youtubeLogObject(t *testing.T, record map[string]any, key string) map[string]any {
	t.Helper()
	// group и ok подтверждают тип поля с деталями одного фактического обмена.
	group, ok := record[key].(map[string]any)
	if !ok {
		t.Fatalf("Отсутствует группа %q: %v", key, record)
	}
	return group
}

// youtubeLogString возвращает обязательное строковое поле JSON, в том числе пустое значение.
func youtubeLogString(t *testing.T, record map[string]any, key string) string {
	t.Helper()
	// value и ok подтверждают тип обязательного поля для дальнейшего сравнения.
	value, ok := record[key].(string)
	if !ok {
		t.Fatalf("Отсутствует строковое поле %q: %v", key, record)
	}
	return value
}

// assertYouTubeStreamDiagnostics проверяет штатный EOF первого RPC и сетевой
// отказ следующего. Запрос продолжения несёт позицию последнего пакета.
func assertYouTubeStreamDiagnostics(t *testing.T, output []byte, level slog.Level) {
	t.Helper()
	// records читает законченный журнал двух RPC одной подписки.
	records := json.NewDecoder(bytes.NewReader(output))
	// want задаёт фазы жизненного цикла до, во время и после обмена.
	want := []string{"start", "first_response", "finish", "start", "finish"}
	// i продвигается при каждой записи фактического gRPC-вызова.
	var i int
	for records.More() {
		// event содержит одну строку JSON до выбора диагностической фазы.
		var event map[string]any
		// err сообщает о повреждении строки вывода.
		if err := records.Decode(&event); err != nil {
			t.Fatal(err)
		}
		if event["msg"] != "chat_provider_request" {
			continue
		}
		if level != slog.LevelDebug || i >= len(want) || event["phase"] != want[i] ||
			event["operation"] != "streamList" || event["level"] != "DEBUG" || event["provider"] != "youtube" {
			t.Fatalf("Неожиданная стадия gRPC на позиции %d: %v", i, event)
		}
		// duration и ok проверяют, что длительность сохранена числом миллисекунд.
		duration, ok := event["duration_ms"].(float64)
		if !ok || duration < 0 {
			t.Fatalf("Запись gRPC потеряла длительность: %v", event)
		}
		switch want[i] {
		case "start":
			// request содержит отправленные параметры, metadata передаёт полный синтетический ключ.
			request := youtubeLogObject(t, event, "request")
			metadata := youtubeLogObject(t, request, "metadata")
			// key и ok подтверждают исходную форму метаданных gRPC.
			key, ok := metadata["x-goog-api-key"].([]any)
			// pageToken отсутствует в первом запросе и продолжает со второго пакета в следующем RPC.
			pageToken := ""
			if i == 3 {
				pageToken = "next"
			}
			if event["result"] != "started" || request["live_chat_id"] != fixtureChatID || request["page_token"] != pageToken ||
				!strings.HasSuffix(youtubeLogString(t, request, "method"), "/StreamList") || !ok || len(key) != 1 || key[0] != fixtureAPIKey {
				t.Fatalf("Журнал не сохранил отправленные поля gRPC: %v", event)
			}
		case "first_response":
			// response содержит выбранные данные полученного пакета без сообщений.
			response := youtubeLogObject(t, event, "response")
			if event["result"] != "received" || response["items_count"] != float64(0) ||
				response["active_poll_present"] != false || response["next_page_token"] != "first" {
				t.Fatalf("Журнал первого ответа не соответствует тихому подтверждению: %v", event)
			}
		case "finish":
			if i == 2 && (event["result"] != "completed" || event["grpc_code"] != "OK" || event["reason"] != "") {
				t.Fatalf("Штатное завершение RPC записано неверно: %v", event)
			}
			if i == 4 && (event["result"] != "failed" || event["grpc_code"] != "Unavailable" || event["reason"] != "network") {
				t.Fatalf("Сбой продолжения RPC записан неверно: %v", event)
			}
		}
		i++
	}
	if level == slog.LevelDebug && i != len(want) {
		t.Fatalf("Ожидалось %d стадий gRPC, получено %d", len(want), i)
	}
}

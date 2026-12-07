package twitch

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"
)

// twitchDiagnosticRecords отбирает записи сетевых операций и проверяет уровень и измерение
// длительности каждого обращения. При пороге INFO подробных записей быть не должно.
func twitchDiagnosticRecords(t *testing.T, data []byte, debug bool) []map[string]any {
	t.Helper()
	// decoder разбирает фактический вывод JSON, result сохраняет порядок выбранных событий.
	decoder := json.NewDecoder(bytes.NewReader(data))
	var result []map[string]any
	for decoder.More() {
		// record содержит одну завершённую запись наблюдаемого обмена.
		var record map[string]any
		// err сообщает об ошибке чтения строки журнала.
		if err := decoder.Decode(&record); err != nil {
			t.Fatal(err)
		}
		if record["msg"] != "chat_provider_request" && record["msg"] != "chat_provider_subscription" {
			continue
		}
		if !debug || record["level"] != "DEBUG" || record["provider"] != "twitch" {
			t.Fatalf("Подробности Twitch появились с неверным порогом или провайдером: %v", record)
		}
		if record["msg"] == "chat_provider_request" {
			// duration и ok проверяют наличие числовой длительности сетевого обращения.
			duration, ok := record["duration_ms"].(float64)
			if !ok || duration <= 0 {
				t.Fatalf("Журнал запроса Twitch не содержит длительности: %v", record)
			}
		}
		result = append(result, record)
	}
	return result
}

// twitchLogObject возвращает обязательную вложенную группу JSON или сообщает об ошибке схемы.
func twitchLogObject(t *testing.T, record map[string]any, key string) map[string]any {
	t.Helper()
	// group и ok подтверждают, что поле содержит группу журнала, доступную для дальнейшей сверки.
	group, ok := record[key].(map[string]any)
	if !ok {
		t.Fatalf("В журнале отсутствует группа %q: %v", key, record)
	}
	return group
}

// assertTwitchHelixDiagnostics проверяет HTTPS Upgrade, приветствие и ответ Helix для того же
// сокета. Успешный HTTP 202 проверяется отдельно от принятия или отклонения подписки.
func assertTwitchHelixDiagnostics(t *testing.T, output []byte, debug bool, socket, responseSocket, subscription string) {
	t.Helper()
	// records содержит Upgrade, welcome, HTTP POST и отдельный результат проверки подписки.
	records := twitchDiagnosticRecords(t, output, debug)
	if !debug {
		return
	}
	if len(records) != 4 {
		t.Fatalf("Ожидалось четыре записи установки подписки, получено %d: %v", len(records), records)
	}
	// upgrade, welcome, post и confirmation отражают последовательные стадии установки подписки.
	upgrade, welcome, post, confirmation := records[0], records[1], records[2], records[3]
	if upgrade["operation"] != "eventsub.websocket.dial" || upgrade["http_status"] != float64(http.StatusSwitchingProtocols) ||
		welcome["operation"] != "eventsub.welcome" || welcome["provider_session_id"] != socket || welcome["result"] != "confirmed" {
		t.Fatalf("Журнал потерял Upgrade или точное приветствие: %v, %v", upgrade, welcome)
	}
	// welcomeBody сохраняет исходный кадр приветствия, включая ID сокета и согласованный keepalive.
	welcomeBody := fmt.Sprintf(`{"metadata":{"message_id":"welcome","message_type":"session_welcome","message_timestamp":%q},"payload":{"session":{"id":%q,"status":"connected","keepalive_timeout_seconds":10,"reconnect_url":null,"connected_at":%q}}}`,
		testTimestamp, socket, testTimestamp)
	if twitchLogObject(t, welcome, "response")["body"] != welcomeBody {
		t.Fatalf("Журнал не сохранил полный кадр приветствия: %v", welcome)
	}
	// request содержит реально переданные метод, заголовки и тело запроса подписки.
	request := twitchLogObject(t, post, "request")
	// body и ok проверяют строковое представление фактического тела POST.
	body, ok := request["body"].(string)
	// bodyFields принимает данные из тела POST, чтобы сверить его смысл без зависимости от порядка ключей.
	var bodyFields map[string]any
	// parseErr показывает, удалось ли прочитать зарегистрированное тело POST.
	parseErr := json.Unmarshal([]byte(body), &bodyFields)
	// headers сохраняет полное значение синтетического токена, auth и headerOK проверяют его форму.
	headers := twitchLogObject(t, request, "headers")
	auth, headerOK := headers["Authorization"].([]any)
	if post["operation"] != "helix.eventsub.subscribe" || post["http_status"] != float64(http.StatusAccepted) ||
		post["result"] != "accepted" || request["method"] != "POST" || !ok || parseErr != nil ||
		!headerOK || len(auth) != 1 || auth[0] != "Bearer "+testAccessToken ||
		bodyFields["type"] != "channel.chat.message" || bodyFields["version"] != "1" ||
		twitchLogObject(t, bodyFields, "transport")["session_id"] != socket ||
		twitchLogObject(t, bodyFields, "condition")["broadcaster_user_id"] != testBroadcasterID ||
		twitchLogObject(t, bodyFields, "condition")["user_id"] != testReaderID {
		t.Fatalf("Журнал не сохранил фактическое обращение Helix: %v", post)
	}
	// reply воспроизводит исходное тело HTTP 202, включая присланный сервером ID сокета.
	reply := `{"data":[` + socketTestSubscription(responseSocket, "enabled", subscription) + `],"total":1,"total_cost":0,"max_total_cost":10}`
	if twitchLogObject(t, post, "response")["body"] != reply ||
		confirmation["msg"] != "chat_provider_subscription" || confirmation["operation"] != "helix.eventsub.subscribe" ||
		confirmation["provider_session_id"] != socket || confirmation["http_status"] != float64(http.StatusAccepted) {
		t.Fatalf("Журнал потерял исходный ответ Helix или результат сверки: %v, %v", post, confirmation)
	}
	if socket == responseSocket {
		if confirmation["result"] != "confirmed" || confirmation["subscription_id"] != subscription {
			t.Fatalf("Принятая подписка не подтверждена в журнале: %v", confirmation)
		}
	} else if confirmation["result"] != "rejected" || confirmation["subscription_id"] != nil || confirmation["reason"] != "subscription_does_not_match_request" {
		t.Fatalf("Чужая подписка подтверждена в журнале или потеряла причину отклонения: %v", confirmation)
	}
}

// assertTwitchDeviceDiagnostics проверяет HTTP-опрос до и после подтверждения устройства.
// Синтетический код и полученная пара сохраняются целиком. Отдельная проверка
// access token должна обращаться к правильной операции и сохранять её результат.
func assertTwitchDeviceDiagnostics(t *testing.T, output []byte, deviceCode string) {
	t.Helper()
	// records сохраняет выдачу кода, два опроса и итоговую проверку токена.
	records := twitchDiagnosticRecords(t, output, true)
	if len(records) != 4 || records[0]["operation"] != "oauth.device.begin" {
		t.Fatalf("Журнал не сохранил обмены OAuth по порядку: %v", records)
	}
	// pollRequest содержит форму, ожидаемую в обоих настоящих запросах с одним кодом.
	pollRequest := url.Values{
		"client_id": {testClientID}, "scopes": {"user:read:chat"}, "device_code": {deviceCode},
		"grant_type": {"urn:ietf:params:oauth:grant-type:device_code"},
	}.Encode()
	// pending, complete и validate описывают два опроса и отдельный запрос подтверждения.
	pending, complete, validate := records[1], records[2], records[3]
	// completeBody содержит исходный JSON со всей синтетической парой токенов.
	completeBody := fmt.Sprintf(`{"access_token":%q,"refresh_token":%q,"scope":["user:read:chat"],"expires_in":3600,"token_type":"bearer"}`, testAccessToken, testRefreshToken)
	if pending["operation"] != "oauth.device.poll" || complete["operation"] != "oauth.device.poll" ||
		pending["http_status"] != float64(http.StatusBadRequest) || complete["http_status"] != float64(http.StatusOK) ||
		pending["result"] != "rejected" || complete["result"] != "succeeded" ||
		twitchLogObject(t, pending, "request")["body"] != pollRequest || twitchLogObject(t, complete, "request")["body"] != pollRequest ||
		twitchLogObject(t, pending, "response")["body"] != `{"status":400,"message":"authorization_pending"}` ||
		twitchLogObject(t, complete, "response")["body"] != completeBody {
		t.Fatalf("Журнал потерял форму опроса или один из двух исходов: %v, %v", pending, complete)
	}
	// auth и ok проверяют форму заголовка OAuth запроса проверки токена.
	auth, ok := twitchLogObject(t, twitchLogObject(t, validate, "request"), "headers")["Authorization"].([]any)
	// target и hasURL подтверждают сохранение фактического пути отдельного запроса.
	target, hasURL := twitchLogObject(t, validate, "request")["url"].(string)
	// reply воспроизводит полный фактический ответ проверки токена.
	reply := fmt.Sprintf(`{"client_id":%q,"user_id":%q,"login":"reader","scopes":["user:read:chat"],"expires_in":3600}`, testClientID, testReaderID)
	if validate["operation"] != "oauth.validate" || validate["result"] != "succeeded" || validate["http_status"] != float64(http.StatusOK) ||
		!hasURL || !strings.HasSuffix(target, "/oauth2/validate") || !ok || len(auth) != 1 || auth[0] != "OAuth "+testAccessToken ||
		twitchLogObject(t, validate, "response")["body"] != reply {
		t.Fatalf("Журнал потерял полные поля отдельной проверки токена: %v", validate)
	}
}

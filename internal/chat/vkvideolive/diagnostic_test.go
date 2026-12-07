package vkvideolive

import (
	"bytes"
	"encoding/json"
	"net/http"
	"testing"
)

// vkLogObject возвращает обязательную вложенную группу JSON или сообщает об ошибке схемы.
func vkLogObject(t *testing.T, record map[string]any, key string) map[string]any {
	t.Helper()
	// group и ok подтверждают, что поле содержит структурированные данные фактического обмена.
	group, ok := record[key].(map[string]any)
	if !ok {
		t.Fatalf("В журнале отсутствует группа %q: %v", key, record)
	}
	return group
}

// assertVKSocketDiagnostics сверяет выдачу токена DevAPI, HTTP Upgrade и ответы Centrifugo.
// Полнота проверяется на точном Bearer, выданном WS-токене, имени канала и исходном ACK.
// wrongConnect и wrongSubscribe обозначают фазу, на которой фикстура отвечает чужим ID.
func assertVKSocketDiagnostics(t *testing.T, output []byte, debug, wrongConnect, wrongSubscribe bool) {
	t.Helper()
	// decoder разбирает фактический вывод JSON, records сохраняет порядок сетевых стадий.
	decoder := json.NewDecoder(bytes.NewReader(output))
	var records []map[string]any
	for decoder.More() {
		// record содержит одну завершённую запись наблюдаемого обмена.
		var record map[string]any
		// err сообщает об ошибке чтения строки журнала.
		if err := decoder.Decode(&record); err != nil {
			t.Fatal(err)
		}
		if record["msg"] != "chat_provider_request" {
			continue
		}
		// duration и ok проверяют наличие числовой длительности сетевого обращения.
		duration, ok := record["duration_ms"].(float64)
		if !debug || record["level"] != "DEBUG" || record["provider"] != "vk_video_live" || !ok || duration <= 0 {
			t.Fatalf("Подробности VK появились с неверным порогом или без длительности: %v", record)
		}
		records = append(records, record)
	}
	if !debug {
		return
	}
	// wantCount исключает команду subscribe, когда сервер отверг открытие сеанса.
	wantCount := 4
	if wrongConnect {
		wantCount = 3
	}
	if len(records) != wantCount {
		t.Fatalf("Ожидалось %d сетевых стадий VK, получено %d: %v", wantCount, len(records), records)
	}
	// token, upgrade и connect представляют первые стадии соединения с Centrifugo.
	token, upgrade, connect := records[0], records[1], records[2]
	// authorization и ok проверяют форму полного синтетического Bearer, отправленного в DevAPI.
	authorization, ok := vkLogObject(t, vkLogObject(t, token, "request"), "headers")["Authorization"].([]any)
	if token["operation"] != "devapi.websocket.token" || token["http_status"] != float64(http.StatusOK) ||
		token["result"] != "succeeded" || !ok || len(authorization) != 1 || authorization[0] != "Bearer "+fixtureAppToken ||
		vkLogObject(t, token, "response")["body"] != `{"data":{"token":"`+fixtureSocketToken+`"}}` {
		t.Fatalf("Журнал потерял запрос DevAPI или исходное тело ответа: %v", token)
	}
	if upgrade["operation"] != "centrifugo.websocket.dial" || upgrade["http_status"] != float64(http.StatusSwitchingProtocols) ||
		upgrade["result"] != "succeeded" {
		t.Fatalf("Журнал потерял исход HTTP Upgrade: %v", upgrade)
	}
	// connectBody сохраняет параметры фактической команды открытия сеанса.
	connectBody := vkLogObject(t, vkLogObject(t, connect, "request"), "body")
	if connect["operation"] != "centrifugo.connect" || connectBody["id"] != float64(1) ||
		vkLogObject(t, connectBody, "connect")["token"] != fixtureSocketToken {
		t.Fatalf("Журнал не сохранил переданный токен соединения: %v", connect)
	}
	if wrongConnect {
		if connect["result"] != "rejected" || connect["reason"] != "unexpected_ack" ||
			vkLogObject(t, connect, "response")["body"] != fixtureConnectReply(21) {
			t.Fatalf("Чужой ACK connect не различим в журнале: %v", connect)
		}
		return
	}
	if connect["result"] != "confirmed" || connect["provider_session_id"] != "fixture-client" ||
		vkLogObject(t, connect, "response")["body"] != fixtureConnectReply(1) {
		t.Fatalf("Журнал не сохранил точное подтверждение сеанса: %v", connect)
	}
	// subscribe и subscribeBody содержат следующий запрос на подписку и его фактическую команду.
	subscribe := records[3]
	subscribeBody := vkLogObject(t, vkLogObject(t, subscribe, "request"), "body")
	if subscribe["operation"] != "centrifugo.subscribe" || subscribeBody["id"] != float64(2) ||
		vkLogObject(t, subscribeBody, "subscribe")["channel"] != fixtureChannel {
		t.Fatalf("Журнал не сохранил ID и точный канал команды подписки: %v", subscribe)
	}
	if wrongSubscribe {
		if subscribe["result"] != "rejected" || subscribe["reason"] != "unexpected_ack" ||
			vkLogObject(t, subscribe, "response")["body"] != fixtureSubscribeReply(22) {
			t.Fatalf("Чужой ACK подписки не различим в журнале: %v", subscribe)
		}
	} else if subscribe["result"] != "confirmed" || vkLogObject(t, subscribe, "response")["body"] != fixtureSubscribeReply(2) {
		t.Fatalf("Журнал потерял исходный ACK с пустым телом подтверждения подписки: %v", subscribe)
	}
}

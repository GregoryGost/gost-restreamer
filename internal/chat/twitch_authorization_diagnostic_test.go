package chat

import (
	"bytes"
	"context"
	"log/slog"
	"testing"
	"time"

	"github.com/GregoryGost/gost-restreamer/internal/chat/twitch"
	"github.com/GregoryGost/gost-restreamer/internal/core"
)

// twitchAuthorizationLogWriter передаёт целую запись JSON обработчику выбранного сценария.
type twitchAuthorizationLogWriter func([]byte) (int, error)

// Write передаёт data синхронному обработчику теста и возвращает число принятых байтов и ошибку.
func (write twitchAuthorizationLogWriter) Write(data []byte) (int, error) { return write(data) }

// TestTwitchDeviceAuthorizationCompletesWhileLogWriteIsBlocked проверяет выдачу кода,
// два опроса в пределах TTL Twitch и замену полномочий в SQLite при задержке одной записи.
func TestTwitchDeviceAuthorizationCompletesWhileLogWriteIsBlocked(t *testing.T) {
	// scenario указывает конкретную запись JSON, которую тест удержит до проверки сохранения.
	for _, scenario := range []struct {
		// name называет этап, operation и message выбирают событие, level отделяет его от соседних уровней.
		name      string
		operation string
		message   string
		level     string
	}{
		{"challenge", `"operation":"device_begin"`, `"msg":"chat_device_code"`, `"level":"INFO"`},
		{"pending", `"operation":"device_poll"`, `"msg":"chat_retry_scheduled"`, `"level":"DEBUG"`},
	} {
		// Подтест получает собственные Manager, SQLite, синтетическую площадку и журнал.
		t.Run(scenario.name, func(t *testing.T) {
			// ctx ограничивает весь сценарий, включая случай, в котором ConnectTwitch ждёт журнала.
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			// store и service предоставляют настоящий CAS над временной SQLite.
			store, service := openChatTestStore(t, ctx)
			// original содержит уже сохранённые полномочия, err сообщает об отказе подготовки аккаунта.
			original, err := service.CreateChatAccount(ctx, core.ChatAccount{Provider: core.ChatTwitch},
				credentialTestBundle("fixture-before-device"), "fixture-before-device-write")
			chatTestOK(t, err)
			// adapter передаёт каждый опрос тесту и выдаёт код с конечным сроком Twitch.
			adapter := &managerTwitchDeviceFixture{
				ctx: ctx, interval: 25 * time.Millisecond, ttl: 3 * time.Second, polls: make(chan managerTwitchPoll, 2),
			}
			// entered сообщает о входе в выбранную запись, release освобождает её после проверки SQLite.
			entered := make(chan struct{}, 1)
			release := make(chan struct{})
			// writer удерживает выбранный этап, отправляя точный JSON в синхронный обработчик.
			writer := twitchAuthorizationLogWriter(func(data []byte) (int, error) {
				if bytes.Contains(data, []byte(scenario.operation)) && bytes.Contains(data, []byte(scenario.message)) && bytes.Contains(data, []byte(scenario.level)) {
					select {
					case entered <- struct{}{}:
					default:
					}
					<-release
				}
				return len(data), nil
			})
			// logger проводит каждое событие через штатный JSON-обработчик, как в приложении.
			logger := slog.New(slog.NewJSONHandler(writer, &slog.HandlerOptions{Level: slog.LevelDebug}))
			// manager применяет штатное состояние попытки, допуск CredentialOwner и запись аккаунта.
			manager, err := NewWithLogger(ctx, service, store, core.DefaultChatLimits(), []core.ChatAdapterPort{adapter}, logger)
			chatTestOK(t, err)
			// returned сообщает о возврате ConnectTwitch, challenge и connectErr читаются только после него.
			returned := make(chan struct{})
			var challenge core.ChatAuthorization
			var connectErr error
			// Горутина вызывает реальный вход Manager, пока тест управляет ответами и выводом.
			go func() {
				defer close(returned)
				challenge, connectErr = manager.ConnectTwitch(ctx, core.ChatAuthorizationRequest{
					Provider: core.ChatTwitch, ClientID: managerTwitchClientID, AccountID: original.Account.ID,
					ExpectedRevision: original.Account.Revision,
				})
			}()
			// Освобождает выбранную запись и дожидается старта и фоновой работы до закрытия базы.
			defer func() {
				close(release)
				cancel()
				<-returned
				// closing и stop ограничивают закрытие независимо от отменённого контекста сценария.
				closing, stop := context.WithTimeout(context.Background(), 3*time.Second)
				defer stop()
				chatTestOK(t, manager.Close(closing))
			}()

			chatTestReceive(t, ctx, returned)
			chatTestOK(t, connectErr)
			if challenge.State != core.ChatAuthorizationPending || challenge.AccountID != original.Account.ID ||
				challenge.UserCode != managerUserCode || challenge.VerificationURI != managerActivationURL {
				t.Fatalf("Не получены параметры Device Code ожидающего аккаунта: %+v", challenge)
			}
			// polling и finish ограничивают наблюдения тем же конечным сроком, который объявлен пользователю.
			polling, finish := context.WithDeadline(ctx, challenge.ExpiresAt)
			defer finish()
			// first принимает исходный запрос кода, second проверяет продолжение после ответа pending.
			first := chatTestReceive(t, polling, adapter.polls)
			first.reply <- twitch.DevicePoll{State: twitch.DevicePending}
			second := chatTestReceive(t, polling, adapter.polls)
			if second.clientID != first.clientID || second.code != first.code || second.at.Before(first.at.Add(adapter.interval)) {
				t.Fatal("Повторный опрос сменил выданный код либо пропустил интервал Twitch")
			}
			// before подтверждает, что незавершённый вход сохранил прежнюю квитанцию полномочий.
			before, err := service.GetChatCredentialResult(polling, original.Account.ID)
			chatTestOK(t, err)
			if before.Credentials.CredentialWriteID != original.Credentials.CredentialWriteID {
				t.Fatal("Ответ pending изменил сохранённые полномочия")
			}
			// replacement содержит обе половины новой пары, которую выдаёт успешный опрос.
			replacement := credentialTestBundle("fixture-after-device")
			second.reply <- twitch.DevicePoll{State: twitch.DeviceComplete, Bundle: &replacement}
			chatTestReceive(t, polling, entered)

			// succeeded и saved сверяют публичный итог и отдельное долговечное чтение, пока Write ещё удерживается.
			succeeded, err := manager.Authorization(polling, challenge.AttemptID)
			chatTestOK(t, err)
			saved, err := service.GetChatCredentialResult(polling, original.Account.ID)
			chatTestOK(t, err)
			if succeeded.State != core.ChatAuthorizationSucceeded || succeeded.AccountID != original.Account.ID ||
				succeeded.UserCode != "" || succeeded.VerificationURI != "" {
				t.Fatalf("Удерживаемая запись задержала подтверждение Device Code: %+v", succeeded)
			}
			if saved.Account.Revision != original.Account.Revision+1 ||
				saved.Credentials.CredentialRevision != original.Credentials.CredentialRevision+1 ||
				saved.Credentials.CredentialWriteID != challenge.AttemptID ||
				saved.Credentials.Bundle.Twitch.AccessToken != replacement.Twitch.AccessToken ||
				saved.Credentials.Bundle.Twitch.RefreshToken != replacement.Twitch.RefreshToken {
				t.Fatal("Удерживаемая запись задержала CAS или изменила сохранённую пару")
			}
		})
	}
}

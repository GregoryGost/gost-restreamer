package vkvideolive

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/GregoryGost/gost-restreamer/internal/api"
	"github.com/GregoryGost/gost-restreamer/internal/chat"
	"github.com/GregoryGost/gost-restreamer/internal/config"
	"github.com/GregoryGost/gost-restreamer/internal/core"
	"github.com/GregoryGost/gost-restreamer/internal/storage"
	"github.com/coder/websocket"
)

// TestVKPublicationsReachChatSSE проверяет передачу текста и фильтрацию от локальной
// подписки VK до публичной SSE-ленты. Следующее открытое сообщение позволяет
// обнаружить лишнюю публикацию без ожидания тайм-аута.
func TestVKPublicationsReachChatSSE(t *testing.T) {
	// ctx ограничивает настройку и чтение HTTP. cancel прекращает запрос при выходе из теста.
	ctx, cancel := context.WithTimeout(t.Context(), 2*fixtureTimeout)
	defer cancel()
	// settings даёт те же бюджеты SQLite, чата и API, что и при обычной сборке приложения.
	settings := config.Default()
	settings.Paths.Data = t.TempDir()
	// ready отмечает ACK подписки. publish разрешает передачу пакета после открытия SSE.
	ready, publish := make(chan struct{}, 1), make(chan struct{})
	// viewerTuple представляет введённый зрителем JSON, совпадающий по структуре с оболочкой VK.
	const viewerTuple = `[ "Введённый текст", "unstyled", [] ]`
	// adapter работает с локальными TLS и WebSocket через штатные транспорт и нормализацию.
	// Обработчик отвечает на обнаружение канала и выдачу токена. Сценарий WebSocket
	// подтверждает команды и удерживает публикации до открытия HTTP-подписки.
	adapter := newProtocolFixture(t, settings.Chat, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/channel":
			assertFixtureBearer(t, r, fixtureAppToken)
			if r.URL.Query().Encode() != "channel_url=streamer" {
				t.Error("Обнаружение должно использовать slug настроенного источника")
			}
			fixtureHTTPReply(w, http.StatusOK, `{"data":{"channel":{"id":`+fixtureChannelID+`}}}`)
		case "/v1/websocket/token":
			fixtureDefaultSocketToken(t, w, r)
		default:
			fixtureSocketReply(t, w, r, func(wsContext context.Context, conn *websocket.Conn) {
				// subscribe содержит команду подписки, ok сообщает об успехе рукопожатия.
				// Обратный вызов подтверждает connect идентификатором из команды клиента.
				subscribe, ok := fixtureAcceptConnect(t, wsContext, conn, func(id int64) bool {
					return writeFixtureText(t, wsContext, conn, fixtureConnectReply(id))
				})
				if !ok || !writeFixtureText(t, wsContext, conn, fixtureSubscribeReply(subscribe.ID)) {
					return
				}
				select {
				case ready <- struct{}{}:
				case <-wsContext.Done():
					return
				}
				select {
				case <-publish:
				case <-wsContext.Done():
					return
				}
				// batch сохраняет порядок площадки. Обе формы начинают пакет, затем идут
				// скрытые записи, пользовательский JSON и открытые сообщения с разными метаданными.
				batch := strings.Join([]string{
					legacyPublicationPush(8101, `["Привет","unstyled",[]]`, true),
					fmt.Sprintf(`{"push":{"channel":%q,"pub":{"data":{"type":"message_v8","data":{"chatMessageSend":{"message":{"id":8101,"text":"Привет","textData":[]}}}}}}}`, fixtureChannel),
					flattenFixturePush(fixtureMessagePush(fixtureChannel, "message", 8102, true, false)),
					flattenFixturePush(fixtureMessagePush(fixtureChannel, "message", 8103, false, true)),
					legacyPublicationPush(8104, viewerTuple, false),
					legacyPublicationPush(8105, fmt.Sprintf(`[%q,"unstyled",[]]`, viewerTuple), true),
					fmt.Sprintf(`{"push":{"channel":%q,"pub":{"data":{"type":"message","data":{"id":8106,"author":{"id":51,"displayName":"Зритель"},"data":[{"type":"text","content":"Дополнительные метаданные","modificator":{}}]}}}}}`, fixtureChannel),
					legacyPublicationPush(8107, "Следующее сообщение", false),
				}, "\n")
				if writeFixtureText(t, wsContext, conn, batch) {
					<-wsContext.Done()
				}
			})
		}
	}))
	// store хранит мигрированную SQLite во временном каталоге, err сообщает об отказе открытия.
	store, err := storage.Open(ctx, settings.DatabasePath(), settings.StorageOptions())
	requirePublicationOK(t, err)
	t.Cleanup(func() {
		// После остановки пользователей закрывает SQLite до удаления каталога.
		requirePublicationOK(t, store.Close())
	})
	// service связывает реальный Store с его оперативными наблюдениями.
	service, err := core.NewService(store, store.Incarnation())
	requirePublicationOK(t, err)
	requirePublicationOK(t, service.ConfigureTelemetry(ctx, settings.TelemetryLimits()))
	// streamID и sourceID связывают проверку SSE с созданным источником в активной Session.
	streamID, sourceID := seedPublicationStream(t, ctx, store, service)
	// manager подключает адаптер после подтверждения наблюдателем публикации выхода.
	manager, err := chat.New(t.Context(), service, store, settings.Chat, []core.ChatAdapterPort{adapter})
	requirePublicationOK(t, err)
	t.Cleanup(func() {
		// Закрывает Manager и дожидается сетевых читателей до отзыва наблюдателей.
		closePublicationResource(t, manager.Close)
	})
	// handler регистрирует обычный HTTP-маршрут ленты.
	handler, err := api.New(api.Config{
		Core: service, Chat: manager, ChatLimits: settings.Chat, Limits: api.Limits(settings.API),
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	requirePublicationOK(t, err)
	t.Cleanup(func() {
		// Дожидается HTTP-обработчиков до закрытия Manager.
		closePublicationResource(t, handler.Close)
	})
	waitFixtureSignal(t, ready)
	// server прослушивает принадлежащий тесту loopback, чтобы проверить настоящие HTTP-кадры и Flush.
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	// request открывает ленту этого потока до появления сообщений.
	request, err := http.NewRequestWithContext(ctx, http.MethodGet,
		server.URL+api.Prefix+"/chat/streams/"+string(streamID)+"/events", nil)
	requirePublicationOK(t, err)
	// response содержит незавершённый поток. Статус и тип подтверждают его открытие.
	response, err := server.Client().Do(request)
	requirePublicationOK(t, err)
	defer func() {
		// Разрывает HTTP-подписку при любом результате чтения.
		_ = response.Body.Close()
	}()
	// mediaType содержит тип ответа без параметров.
	mediaType, _, err := mime.ParseMediaType(response.Header.Get("Content-Type"))
	if response.StatusCode != http.StatusOK || err != nil || mediaType != "text/event-stream" {
		t.Fatalf("Ожидался HTTP-поток SSE, получены статус %d и Content-Type %q", response.StatusCode, response.Header.Get("Content-Type"))
	}
	close(publish)
	// frames читает полные строки из одного HTTP-потока без переподключения или повтора из снимка.
	frames := bufio.NewScanner(response.Body)
	requirePublicationSSE(t, frames, sourceID, "8101", "Привет")
	requirePublicationSSE(t, frames, sourceID, "8104", viewerTuple)
	requirePublicationSSE(t, frames, sourceID, "8105", viewerTuple)
	requirePublicationSSE(t, frames, sourceID, "8106", "Дополнительные метаданные")
	requirePublicationSSE(t, frames, sourceID, "8107", "Следующее сообщение")
}

// legacyPublicationPush создаёт публикацию message с числовым id и заданным content.
// endBlock добавляет отдельный пустой фрагмент, которым VK завершает текстовый блок.
func legacyPublicationPush(id int64, content string, endBlock bool) string {
	// marker содержит второй фрагмент только у публикаций с подтверждённой оболочкой VK.
	marker := ""
	if endBlock {
		marker = `,{"type":"text","content":"","modificator":"BLOCK_END","donation":false}`
	}
	return fmt.Sprintf(`{"push":{"channel":%q,"pub":{"data":{"type":"message","data":{"id":%d,"author":{"id":51,"displayName":"Зритель"},"isPrivate":false,"isDeleted":false,"data":[{"type":"text","content":%q,"modificator":"","donation":false}%s]}}}}}`,
		fixtureChannel, id, content, marker)
}

// requirePublicationOK прерывает тест t, если подготовка фикстуры завершилась с err.
func requirePublicationOK(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// closePublicationResource ждёт завершения closeResource с отдельным сроком.
// Контекст теста к началу t.Cleanup уже отменён.
func closePublicationResource(t *testing.T, closeResource func(context.Context) error) {
	t.Helper()
	// ctx ограничивает закрытие, cancel освобождает его таймер.
	ctx, cancel := context.WithTimeout(context.Background(), fixtureTimeout)
	defer cancel()
	// err сообщает об ошибке освобождения ресурса, оставляя остальным обработчикам очистки возможность завершиться.
	if err := closeResource(ctx); err != nil {
		t.Error(err)
	}
}

// requirePublicationSSE читает из frames следующее сообщение, пропуская только
// комментарии и статусы источника. Проверяет его идентичность и полный текст
// в обоих публичных полях. sourceID, id и text задают ожидаемую публикацию.
func requirePublicationSSE(t *testing.T, frames *bufio.Scanner, sourceID core.ID, id, text string) {
	t.Helper()
	// name и data накапливают обязательные строки текущего кадра до пустого разделителя.
	name, data := "", ""
	for frames.Scan() {
		// line содержит очередную строку SSE без завершающего перевода строки.
		line := frames.Text()
		switch {
		case strings.HasPrefix(line, "event: "):
			name = strings.TrimPrefix(line, "event: ")
		case strings.HasPrefix(line, "data: "):
			data = strings.TrimPrefix(line, "data: ")
		case line == "":
			switch name {
			case "", "chat.source_status":
				name, data = "", ""
			case "chat.message":
				// event хранит публичные поля оболочки и сообщения для сравнения с ожидаемыми значениями.
				var event struct {
					// Kind повторяет тип события в JSON.
					Kind string `json:"kind"`
					// Message содержит открытые атрибуты публикации.
					Message struct {
						Source   core.ID `json:"chat_source_id"`      // Source определяет привязку к настройкам.
						Provider string  `json:"provider"`            // Provider различает платформу и тестовую ленту.
						Channel  string  `json:"channel_id"`          // Channel задаёт обнаруженную беседу VK.
						ID       string  `json:"provider_message_id"` // ID хранит уникальный идентификатор площадки.
						Text     string  `json:"text"`                // Text содержит полный видимый текст.
						Parts    []struct {
							Kind string `json:"kind"` // Kind указывает тип фрагмента.
							Text string `json:"text"` // Text содержит видимый текст фрагмента.
						} `json:"parts"` // Parts перечисляет фрагменты в порядке отрисовки.
					} `json:"message"`
				}
				requirePublicationOK(t, json.Unmarshal([]byte(data), &event))
				// message сохраняет значения из фактической SSE-нагрузки.
				message := event.Message
				if event.Kind != name || message.Source != sourceID || message.Provider != "vk_video_live" ||
					message.Channel != fixtureChannelID || message.ID != id || message.Text != text ||
					len(message.Parts) != 1 || message.Parts[0].Kind != "text" || message.Parts[0].Text != text {
					t.Fatalf("Ожидалась публикация %s с текстом %q и одной совпадающей частью, получено %s", id, text, data)
				}
				return
			default:
				t.Fatalf("Во время ожидания публикации %s пришло событие %q", id, name)
			}
		}
	}
	t.Fatalf("SSE завершился во время ожидания публикации %s: %v", id, frames.Err())
}

// seedPublicationStream сохраняет единственную привязку VK к синтетическому выходу.
// Запуск и первое подтверждение публикации оформляются штатными наблюдателями.
// ctx ограничивает запись, store и service разделяют одну временную базу.
func seedPublicationStream(t *testing.T, ctx context.Context, store *storage.Store, service *core.Service) (core.ID, core.ID) {
	// stream даёт реальный идентификатор маршруту SSE, err сообщает об отказе подготовки.
	stream, err := service.CreateStream(ctx, core.Stream{Name: "Тестовый поток VK", PublicationKey: "synthetic-publication"})
	requirePublicationOK(t, err)
	// profile содержит допустимый медиаснимок, необходимый для сохранения выхода.
	profile, err := service.CreateProfile(ctx, core.TranscodeProfile{Name: "Профиль тестового потока", Profile: core.GroupProfile{
		Mode: core.ModeCopy, LiveAudioMode: core.LiveAudioCopy, Encoding: core.DefaultEncoding(core.ModeCopy, core.VideoEncoderSVTAV1, core.RateControlCBR),
		Format: core.MediaFormat{
			Video: core.VideoFormat{Codec: core.CodecAV1, Width: 640, Height: 360, FrameRate: core.FrameRate{Numerator: 30, Denominator: 1},
				CodecProfile: "main", PixelFormat: "yuv420p", BitDepth: 8, Color: core.ColorInfo{Range: "limited", Primaries: "bt709", Transfer: "bt709", Matrix: "bt709"}},
			Audio: core.AudioFormat{Codec: core.CodecAAC, CodecProfile: "LC", SampleRateHz: 48000, Channels: 2, ChannelLayout: "stereo"},
		},
		VideoEncoding: core.VideoEncoding{TargetBitrateBPS: 4000000, MaxBitrateBPS: 4000000, BufferBits: 8000000, GOPFrames: 30, ClosedGOP: true},
		AudioEncoding: core.AudioEncoding{BitrateBPS: 128000},
	}})
	requirePublicationOK(t, err)
	// group связывает профиль, поток и назначение, которое покрывает источник чата.
	group, err := service.CreateGroup(ctx, core.TranscodeGroup{Name: "Тестовая группа", StreamID: stream.ID, ProfileID: profile.ID})
	requirePublicationOK(t, err)
	// destination участвует только как конфигурация. Подключение к указанному адресу не открывается.
	destination, err := service.CreateDestination(ctx, core.Destination{Name: "Тестовый выход VK", StreamID: stream.ID, GroupID: group.ID,
		Platform: "custom", Endpoint: "rtmp://example.test/live", StreamKey: "synthetic-output", Enabled: true})
	requirePublicationOK(t, err)
	// credentials содержит синтетические реквизиты локального DevAPI с ещё действующим сроком.
	credentials := fixtureCredentials(fixtureAppToken).Bundle
	credentials.VKVideoLive.ExpiresAt = time.Now().Add(time.Hour).UTC().Truncate(time.Microsecond)
	// account содержит сохранённую конфигурацию, через которую Manager загружает реквизиты.
	account, err := service.CreateChatAccount(ctx, core.ChatAccount{Provider: core.ChatVKVideoLive}, credentials, "vk-fixture-write")
	requirePublicationOK(t, err)
	// options задаёт нормальные настройки источника VK.
	options, err := core.NewChatOptions(core.ChatVKVideoLive)
	requirePublicationOK(t, err)
	// source связывает указанное назначение, аккаунт и slug, известный локальному DevAPI.
	source, err := service.CreateChatSource(ctx, core.ChatSource{DestinationID: destination.ID, AccountID: account.Account.ID,
		Provider: core.ChatVKVideoLive, ChannelHint: "streamer", Enabled: true, Options: options})
	requirePublicationOK(t, err)
	// asset обеспечивает обязательное значение AssetID у сохранённого снимка заглушки.
	asset, err := service.CreateAsset(ctx, "Тестовая заглушка")
	requirePublicationOK(t, err)
	// profileKey и canonical описывают тот же профиль в синтетическом артефакте.
	profileKey, canonical, err := core.ProfileIdentity(profile.Profile)
	requirePublicationOK(t, err)
	// fallback связывает заглушку и её таймеры со снимком выхода.
	fallback := stream.Fallback
	fallback.AssetID = asset.ID
	fallback.Watchdog = core.WatchdogPolicy{VideoTimeout: time.Second, AudioTimeout: time.Second, RecoveryWindow: time.Second, KeyframeTimeout: time.Second}
	// now задаёт времена записей с точностью SQLite. record формирует начальную ревизию для переданного ID.
	now := time.Now().UTC().Truncate(time.Microsecond)
	record := func(id core.ID) core.Record { return core.Record{ID: id, Revision: 1, CreatedAt: now, UpdatedAt: now} }
	// session представляет уже запущенный родитель с неизменяемым снимком потока.
	session := core.Session{Record: record("vk-session"), StreamID: stream.ID, Incarnation: store.Incarnation(),
		Lifecycle: 1, State: core.SessionRunning, Issued: true, Snapshot: core.SessionSnapshot{Stream: stream}}
	// output представляет выданную попытку с валидным снимком. Медиафайл для чата не открывается.
	output := core.SessionOutput{Record: record("vk-output"), SessionID: session.ID, Generation: 1,
		Attached: true, DesiredRunning: true, Attempt: 1, Issued: true,
		Snapshot: core.OutputSnapshot{Destination: destination, Profile: profile, Group: group, Fallback: fallback,
			Artifact: core.ArtifactManifest{GenerationID: "vk-generation", AssetID: asset.ID, VariantID: "vk-variant",
				Profile: profile.Profile, ProfileKey: profileKey, CanonicalProfile: canonical, VerifiedFormat: profile.Profile.Format,
				SourceHash: "synthetic-source", GeneratorVersion: core.CurrentFallbackGeneratorVersion,
				ManagedPath: "variants/synthetic.mp4", SizeBytes: 512, ContentHash: "synthetic-content"}}}
	// start и startOutput удостоверяют успешные попытки запуска сессии и её выхода.
	start := publicationReceipt(record("vk-start"), session, stream.ID, core.CommandStartSession)
	startOutput := publicationReceipt(record("vk-start-output"), session, output.ID, core.CommandStartOutput)
	startOutput.OutputID, startOutput.OutputGeneration = output.ID, output.Generation
	// Функция пишет сессию, выход и обе квитанции одним согласованным набором.
	requirePublicationOK(t, store.Write(ctx, func(r core.Repositories) error {
		// err сообщает о первой ошибке записи и приводит к откату всей фикстуры.
		if err := r.Runtime.InsertSession(ctx, session); err != nil {
			return err
		}
		if err := r.Runtime.InsertOutput(ctx, output); err != nil {
			return err
		}
		if err := r.Runtime.InsertReceipt(ctx, start); err != nil {
			return err
		}
		return r.Runtime.InsertReceipt(ctx, startOutput)
	}))
	// sessionObserver подтверждает оперативного владельца чата для сохранённой Session.
	sessionObserver, err := service.OpenSessionObserver(ctx, publicationFence(start))
	requirePublicationOK(t, err)
	t.Cleanup(func() {
		// Отзывает родительского наблюдателя перед закрытием базы.
		closePublicationResource(t, sessionObserver.Close)
	})
	sessionObserver.NotifyChatRunning()
	// outputObserver позволяет отметить первую публикацию конкретной попытки выхода.
	outputObserver, err := service.OpenOutputObserver(ctx, publicationFence(startOutput))
	requirePublicationOK(t, err)
	t.Cleanup(func() {
		// Отзывает наблюдателя выхода перед закрытием SessionObserver.
		closePublicationResource(t, outputObserver.Close)
	})
	requirePublicationOK(t, outputObserver.Observe(ctx, core.OutputObservation{State: core.OutputPublishing}))
	return stream.ID, source.ID
}

// publicationReceipt удостоверяет успешный старт kind с указанным target в session.
// record задаёт идентичность команды и время её сохранения.
func publicationReceipt(record core.Record, session core.Session, target core.ID, kind core.CommandKind) core.CommandReceipt {
	// digest хранит SHA-256 синтетической команды, соответствующий сохраняемому Identity.
	digest := sha256.Sum256([]byte(record.ID))
	return core.CommandReceipt{Record: record, RequestID: string(record.ID), Kind: kind, TargetID: target,
		Identity: []byte(record.ID), Fingerprint: hex.EncodeToString(digest[:]),
		SessionID: session.ID, Incarnation: session.Incarnation, Lifecycle: session.Lifecycle, Attempt: 1, Status: core.CommandSucceeded}
}

// publicationFence переносит из receipt точное доказательство исполнения для наблюдателя.
func publicationFence(receipt core.CommandReceipt) core.ExecutionFence {
	return core.ExecutionFence{CommandID: receipt.ID, SessionID: receipt.SessionID, Incarnation: receipt.Incarnation, Lifecycle: receipt.Lifecycle,
		OutputID: receipt.OutputID, OutputGeneration: receipt.OutputGeneration, Attempt: receipt.Attempt}
}

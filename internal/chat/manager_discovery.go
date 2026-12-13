package chat

import (
	"context"
	"errors"
	"log/slog"
	"math/rand/v2"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/GregoryGost/gost-restreamer/internal/chat/diagnostic"
	"github.com/GregoryGost/gost-restreamer/internal/core"
)

// BroadcastChoices содержит публичный набор эфиров одного точного поколения обнаружения YouTube.
type BroadcastChoices struct {
	// Session и SourceID связывают выбор с точным запуском и источником.
	Session  core.RuntimeSessionFence
	SourceID core.ID
	// SourceRevision и DiscoveryGeneration требуются при последующем SelectBroadcast.
	SourceRevision      uint64
	DiscoveryGeneration uint64
	// Broadcasts содержит доступные в этом поколении варианты без полномочий.
	Broadcasts []core.ChatBroadcast
}

// broadcastChoices хранит публичный набор, который ещё можно использовать для выбора.
type broadcastChoices struct {
	// generation меняется при каждом новом наборе обнаружения.
	generation uint64
	// values принадлежит Manager, который выдаёт наружу отдельную копию.
	values []core.ChatBroadcast
}

// discoveryVideo хранит видео текущего поколения и определяет, можно ли искать ему замену.
type discoveryVideo struct {
	// id закрепляет известное видео для следующего вызова videos.list.
	id string
	// explicit сохраняет выбор оператора до прекращения этого поколения источника.
	explicit bool
}

// youtubeStartupSearchOffsets задаёт сроки повторов от первой пустой выдачи поиска YouTube.
var youtubeStartupSearchOffsets = [...]time.Duration{10 * time.Second, 30 * time.Second, 60 * time.Second}

// chatDiscoveryFunc выполняет один сетевой шаг обнаружения с полномочиями источника.
type chatDiscoveryFunc func(context.Context, core.ChatSource, core.ChatCredentials) (core.ChatDiscovery, error)

// startDiscoveryLocked занимает слот, копирует исходную конфигурацию и запускает отдельное обнаружение.
func (m *Manager) startDiscoveryLocked(member *managedSource) {
	member.discoveryStarted = true
	// source принадлежит только этому вызову адаптера, не меняясь при переименовании.
	source := member.value
	// adapter выбирается из неизменяемой регистрации по провайдеру источника.
	adapter := m.adapters[source.Provider]
	if adapter == nil {
		m.setSourceStatusLocked(member, core.ChatFailed, core.ChatReasonConfiguration)
		return
	}
	m.discovering++
	// Callback завершает физический этап обнаружения и только затем возвращает его слот.
	m.work.Go(func() { m.discover(member, source, adapter) })
}

// discover повторяет отменяемые попытки только при временных отказах либо ожидании эфира.
// Сетевой результат применяется лишь к исходному поколению и подтверждённым выходам.
func (m *Manager) discover(member *managedSource, source core.ChatSource, adapter core.ChatAdapterPort) {
	defer m.finishDiscovery()
	// retries задаёт бюджет этого поколения, video сохраняет выбор до подтверждения чата.
	retries := newRetrySchedule(m, source.Provider, "discover")
	var video discoveryVideo
	// scope хранит идентификаторы источника. ctx добавляет ID очередной попытки обнаружения.
	scope := sessionDiagnostic(member.ctx, member.session, source.AccountID, slog.String("source_id", string(source.ID)))
	ctx := scope
	// Запись отмечает прекращение обнаружения из-за отзыва этого поколения источника.
	defer func() {
		if ctx.Err() != nil {
			diagnostic.Event(ctx, m.logger, slog.LevelInfo, "chat_discovery_result", source.Provider, "discover",
				slog.String("result", "canceled"), slog.String("reason", "canceled"))
		}
	}()
	// resolver доступен адаптерам, которые могут проверять известное видео без нового поиска.
	resolver, _ := adapter.(core.ChatBroadcastResolver)
	// searcher разрешает стартовые повторы. firstEmptyAt отмечает пустую выдачу,
	// startupIndex указывает следующий срок серии после уже запланированных повторов.
	searcher, _ := adapter.(core.ChatStartupSearcher)
	var firstEmptyAt time.Time
	startupIndex := 0
	for member.ctx.Err() == nil {
		if !retries.waitForSlot(ctx) {
			return
		}
		ctx = m.attemptDiagnostic(scope)
		m.reportDiscovery(ctx, member, core.ChatDiscovering, core.ChatReasonNone)
		// lookup выбирает обычный поиск, быструю попытку либо перепроверку известного видео.
		lookup := adapter.Discover
		if resolver != nil && video.id != "" {
			// Перепроверка использует video.id этого поколения до обработки нового результата.
			lookup = func(ctx context.Context, source core.ChatSource, credentials core.ChatCredentials) (core.ChatDiscovery, error) {
				return resolver.DiscoverBroadcast(ctx, source, credentials, video.id)
			}
		} else if searcher != nil && startupIndex != 0 {
			lookup = searcher.RetryStartupSearch
		}
		// found содержит проверяемое обнаружение, err сообщает о временном отказе либо отсутствии доступа.
		found, err := m.discoverOnce(ctx, member, source, lookup, retries)
		if member.ctx.Err() != nil {
			return
		}
		// reason объясняет следующий запрос в журнале планировщика.
		var reason string
		if err != nil {
			// state и cause сообщают о причине безопасным типизированным значением.
			state, cause := credentialStatus(err)
			m.reportDiscovery(ctx, member, state, cause)
			if terminalReaderState(state) {
				return
			}
			// delay сохраняет ограничения поиска канала и проверки полномочий.
			delay := found.RetryAfter
			// retry содержит безопасный интервал, указанный на границе полномочий.
			if retry := credentialRetry(err); retry != nil {
				delay = max(delay, retry.RetryAfter)
			}
			found = core.ChatDiscovery{RetryAfter: delay, StartupRetryAfter: delay}
			reason = string(cause)
		} else {
			// repeat разрешает новый запрос после применения результата.
			var repeat bool
			repeat, reason = m.useDiscovery(ctx, member, source.Provider, found, &video, resolver != nil)
			if !repeat {
				return
			}
		}
		if video.id != "" {
			searcher = nil
		}
		if searcher != nil && firstEmptyAt.IsZero() && found.SearchEmpty && reason == string(core.ChatReasonNoBroadcast) {
			firstEmptyAt = time.Now()
		}
		if searcher != nil && !firstEmptyAt.IsZero() {
			// earliest учитывает обязательную паузу и исключает уже пропущенные сроки.
			earliest := time.Now().Add(found.StartupRetryAfter)
			// slotAt указывает первый срок, который позволяет общее ограничение попыток.
			if slotAt := retries.nextSlotAt(); slotAt.After(earliest) {
				earliest = slotAt
			}
			for startupIndex < len(youtubeStartupSearchOffsets) && firstEmptyAt.Add(youtubeStartupSearchOffsets[startupIndex]).Before(earliest) {
				startupIndex++
			}
			if startupIndex < len(youtubeStartupSearchOffsets) {
				// delay ждёт следующего срока серии после освобождения сетевого слота.
				delay := time.Until(firstEmptyAt.Add(youtubeStartupSearchOffsets[startupIndex]))
				startupIndex++
				logChatRetry(ctx, m.logger, source.Provider, "discover", "startup", reason, delay, found.StartupRetryAfter)
				if !waitRetry(ctx, delay) {
					return
				}
				continue
			}
			searcher = nil
		}
		if !retries.wait(ctx, reason, found.RetryAfter) {
			return
		}
	}
}

// finishDiscovery освобождает физический слот и допускает ожидающих участников.
func (m *Manager) finishDiscovery() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.discovering--
	m.scheduleSourcesLocked()
}

// discoverOnce получает полномочия и выполняет lookup в одном конечном бюджете.
// После раннего HTTP 401 от VK Видео Live слот запроса уже свободен. Метод проверяет исходный
// допуск, восстанавливает полномочия и повторяет запрос один раз с тем же ограничением времени.
// Задержка первого 401 сохраняется, если понадобится новая плановая попытка.
func (m *Manager) discoverOnce(ctx context.Context, member *managedSource, source core.ChatSource, lookup chatDiscoveryFunc, retries *retrySchedule) (core.ChatDiscovery, error) {
	if !m.lockSourceAdmission(member.ctx, member) {
		return core.ChatDiscovery{}, member.ctx.Err()
	}
	// limited и cancel ограничивают всю конечную попытку, включая очередь сетевого слота.
	limited, cancel := context.WithTimeout(ctx, m.limits.HTTPTimeout)
	retries.recordStart()
	m.mu.Unlock()
	// flush выводит ход обнаружения после последнего сетевого шага и возврата его слота.
	limited, flush := diagnostic.Stage(limited)
	defer flush()
	defer cancel()
	diagnostic.Event(limited, m.logger, slog.LevelDebug, "chat_discovery_result", source.Provider, "discover", slog.String("result", "started"))
	// credentials содержит серверный набор источника, err сообщает об отказе его владельца.
	credentials, err := m.credentials.Credentials(limited, source.AccountID)
	if err != nil {
		return core.ChatDiscovery{}, err
	}
	// found принимает результат обнаружения, err отличает ранний отказ токена от других ошибок.
	found, err := m.discoverWithCredentials(limited, member, source, lookup, credentials)
	if source.Provider != core.ChatVKVideoLive || !errors.Is(err, core.ErrChatAppTokenRejected) {
		return found, err
	}
	// delay задаёт минимальный интервал перед новой попыткой, если восстановление не завершит поиск.
	var delay time.Duration
	// retry содержит задержку исходного HTTP 401, когда площадка её указала.
	if retry := credentialRetry(err); retry != nil {
		delay = retry.RetryAfter
	}
	if !m.lockSourceAdmission(limited, member) {
		return core.ChatDiscovery{RetryAfter: delay}, limited.Err()
	}
	m.mu.Unlock()
	credentials, err = m.refreshRejectedCredentials(limited, credentials)
	if err != nil {
		return core.ChatDiscovery{RetryAfter: delay}, err
	}
	found, err = m.discoverWithCredentials(limited, member, source, lookup, credentials)
	found.RetryAfter = max(found.RetryAfter, delay)
	return found, err
}

// discoverWithCredentials проверяет набор и получает HTTP-слот под сроком ctx.
// Если во время ожидания слота допуск исходного источника изменился, метод освобождает слот
// перед ожиданием барьера. lookup выполняет уже выбранный шаг после получения допуска.
func (m *Manager) discoverWithCredentials(ctx context.Context, member *managedSource, source core.ChatSource, lookup chatDiscoveryFunc, credentials core.ChatCredentials) (core.ChatDiscovery, error) {
	if credentials.AccountID != source.AccountID || credentials.Provider != source.Provider || credentials.Validate() != nil {
		return core.ChatDiscovery{}, core.ErrInvalid
	}
	for m.lockSourceAdmission(ctx, member) {
		m.mu.Unlock()
		select {
		case m.discoverSlots <- struct{}{}:
		case <-ctx.Done():
			return core.ChatDiscovery{}, ctx.Err()
		}
		m.mu.Lock()
		if ctx.Err() == nil && m.currentDiscoveryLocked(ctx, member) {
			m.mu.Unlock()
			// Функция освобождает сетевой слот после фактического возврата адаптера.
			defer func() { <-m.discoverSlots }()
			return lookup(ctx, source, credentials)
		}
		m.mu.Unlock()
		<-m.discoverSlots
	}
	return core.ChatDiscovery{}, ctx.Err()
}

// useDiscovery применяет сетевой результат found к источнику member. Возвращает необходимость
// нового запроса и его причину. ctx сохраняет идентификатор попытки при публикации результата.
// При supportsResolution ранее выбранное видео перепроверяется отдельно от поиска.
func (m *Manager) useDiscovery(ctx context.Context, member *managedSource, provider core.ChatProvider, found core.ChatDiscovery, video *discoveryVideo, supportsResolution bool) (bool, string) {
	// choices содержит ограниченные проверенные варианты, ok подтверждает соблюдение входного бюджета.
	choices, ok := boundedBroadcasts(found.Broadcasts, min(m.limits.SnapshotMetadataBytes, m.limits.UpstreamHTTPBytes))
	if !ok || found.RetryAfter < 0 || found.StartupRetryAfter < 0 || found.State != "" && found.State.Validate() != nil || found.Reason.Validate() != nil || found.ChannelID != "" && !validDiscoveryID(found.ChannelID) || provider != core.ChatYouTube && len(choices) > 0 {
		m.reportDiscovery(ctx, member, core.ChatFailed, core.ChatReasonConfiguration)
		return false, ""
	}
	if terminalReaderState(found.State) {
		m.reportDiscovery(ctx, member, found.State, found.Reason)
		return false, ""
	}
	if supportsResolution && video.id != "" && len(choices) == 0 && found.State != core.ChatRetrying {
		if video.explicit {
			// reason объясняет завершение выбранного видео или отсутствие подтверждённых данных о нём.
			reason := found.Reason
			if reason == core.ChatReasonNone {
				reason = core.ChatReasonUnavailable
			}
			m.reportDiscovery(ctx, member, core.ChatFailed, reason)
			return false, ""
		}
		// Автоматически найденное видео больше недоступно. Следующая попытка снова ищет эфир.
		*video = discoveryVideo{}
		m.reportDiscovery(ctx, member, core.ChatDiscovering, core.ChatReasonNoBroadcast)
		return true, string(core.ChatReasonNoBroadcast)
	}
	// channel содержит фактический чат. started содержит при наличии платформенное время эфира.
	channel := found.ChannelID
	var started *time.Time
	if len(choices) > 0 {
		// choice устанавливается единственным результатом или явным выбором текущего поколения.
		var choice core.ChatBroadcast
		if video.id != "" {
			// index ищет только ранее выбранное видео, сохраняя выбор до конца поколения настройки.
			index := slices.IndexFunc(choices, func(value core.ChatBroadcast) bool { return value.VideoID == video.id })
			if index >= 0 {
				choice = choices[index]
			} else if supportsResolution {
				m.reportDiscovery(ctx, member, core.ChatFailed, core.ChatReasonConfiguration)
				return false, ""
			}
		} else if len(choices) == 1 {
			choice = choices[0]
			if supportsResolution && choice.ChannelID == "" {
				video.id = choice.VideoID
			}
		} else {
			if !m.offerChoices(ctx, member, choices) {
				return false, ""
			}
			select {
			case <-member.ctx.Done():
				return false, ""
			case choice = <-member.selection:
				*video = discoveryVideo{id: choice.VideoID, explicit: true}
				if supportsResolution {
					// Чат мог перейти к другому видео, пока оператор выбирал из списка.
					m.reportDiscovery(ctx, member, core.ChatDiscovering, core.ChatReasonNone)
					return true, "resolve_broadcast"
				}
			}
		}
		channel, started = choice.ChannelID, choice.StartedAt
	}
	if channel != "" {
		m.acceptDiscovery(ctx, member, channel, started)
		return false, ""
	}
	// state и reason сохраняют проверенные статусы адаптера и дают безопасное ожидание по умолчанию.
	state, reason := found.State, found.Reason
	if state != core.ChatRetrying && (state != core.ChatDiscovering || !supportsResolution) {
		state = core.ChatWaitingChat
	}
	if reason == core.ChatReasonNone {
		reason = core.ChatReasonNoBroadcast
	}
	m.reportDiscovery(ctx, member, state, reason)
	return true, string(reason)
}

// validDiscoveryID ограничивает внешний идентификатор чата или видео до удержания в реестре.
func validDiscoveryID(value string) bool {
	return len(value) <= core.ChatIDBytes && strings.TrimSpace(value) != "" && utf8.ValidString(value) && !strings.ContainsRune(value, 0)
}

// boundedBroadcasts проверяет число, логический объём и уникальность публичных кандидатов.
func boundedBroadcasts(values []core.ChatBroadcast, budget uint64) ([]core.ChatBroadcast, bool) {
	if len(values) > managerPageSize {
		return nil, false
	}
	// result изолирует изменяемые временные метки, seen исключает неоднозначный выбор VideoID.
	result := make([]core.ChatBroadcast, 0, len(values))
	seen := make(map[string]struct{}, len(values))
	// size накапливает только предусмотренное контрактом логическое удержание.
	var size uint64
	// value проходит структурную проверку прежде, чем попадёт в RAM-выбор.
	for _, value := range values {
		if !validDiscoveryID(value.VideoID) || value.ChannelID != "" && !validDiscoveryID(value.ChannelID) || len(value.Title) > core.ChatNameBytes || !utf8.ValidString(value.Title) || strings.ContainsRune(value.Title, 0) {
			return nil, false
		}
		// exists обнаруживает повтор VideoID в ответе адаптера.
		if _, exists := seen[value.VideoID]; exists {
			return nil, false
		}
		seen[value.VideoID] = struct{}{}
		if value.StartedAt != nil {
			// stamp приводит достоверное платформенное время к UTC и отвергает нулевую дату.
			stamp := value.StartedAt.UTC().Truncate(time.Microsecond)
			if stamp.IsZero() || stamp.Year() < 1 || stamp.Year() > 9999 {
				return nil, false
			}
			value.StartedAt = &stamp
		}
		size += uint64(256 + len(value.VideoID) + len(value.Title) + len(value.ChannelID))
		if size > budget {
			return nil, false
		}
		result = append(result, value)
	}
	return result, true
}

// currentDiscoveryLocked проверяет актуальность привязки, конфигурационный допуск и точные выходы.
func (m *Manager) currentDiscoveryLocked(ctx context.Context, member *managedSource) bool {
	return m.sourceAttachedLocked(member) && m.checkOutputProofsLocked(ctx, member.session.owner, member.outputs)
}

// lockSourceAdmission ждёт актуального допуска исходного поколения и оставляет m.mu
// захваченным при успехе. Отзыв поколения отменяет ожидание вместе с исходным контекстом.
func (m *Manager) lockSourceAdmission(ctx context.Context, member *managedSource) bool {
	// Callback проверяет только точный источник данного этапа обнаружения.
	return m.lockAdmission(ctx, func() bool { return m.currentDiscoveryLocked(ctx, member) })
}

// reportDiscovery применяет state и reason после проверки исходной привязки member. ctx передаёт
// корреляцию в журнал после освобождения допуска. Начало сетевой попытки фиксирует discoverOnce.
func (m *Manager) reportDiscovery(ctx context.Context, member *managedSource, state core.ChatSourceState, reason core.ChatReason) {
	if !m.lockSourceAdmission(member.ctx, member) {
		return
	}
	m.setSourceStatusLocked(member, state, reason)
	// provider берётся из принятой конфигурации источника под защитой Manager.mu.
	provider := member.value.Provider
	m.mu.Unlock()
	if state == core.ChatDiscovering && reason == core.ChatReasonNone {
		return
	}
	// level отделяет регулярное ожидание от отказа. result описывает принятый этап обнаружения.
	level, result := slog.LevelDebug, "pending"
	switch {
	case state == core.ChatWaitingChat:
		result = "waiting"
	case state == core.ChatRetrying:
		level, result = slog.LevelWarn, "retrying"
	case state == core.ChatStopped:
		level, result = slog.LevelInfo, "stopped"
	case terminalReaderState(state):
		level, result = slog.LevelWarn, "failed"
	}
	diagnostic.Event(ctx, m.logger, level, "chat_discovery_result", provider, "discover",
		slog.String("result", result), slog.String("state", string(state)), slog.String("reason", string(reason)))
}

// offerChoices сохраняет уникальное поколение набора и переводит текущую привязку в ожидание выбора.
func (m *Manager) offerChoices(ctx context.Context, member *managedSource, values []core.ChatBroadcast) bool {
	if !m.lockSourceAdmission(member.ctx, member) {
		return false
	}
	// provider связывает результат с принятой конфигурацией.
	provider := member.value.Provider
	if m.nextDiscovery == ^uint64(0) {
		m.setSourceStatusLocked(member, core.ChatFailed, core.ChatReasonLimit)
		m.mu.Unlock()
		diagnostic.Event(ctx, m.logger, slog.LevelWarn, "chat_discovery_result", provider, "discover",
			slog.String("result", "failed"), slog.String("reason", string(core.ChatReasonLimit)))
		return false
	}
	m.nextDiscovery++
	member.discovery = &broadcastChoices{generation: m.nextDiscovery, values: values}
	m.setSourceStatusLocked(member, core.ChatWaitingChat, core.ChatReasonSelectionRequired)
	m.mu.Unlock()
	diagnostic.Event(ctx, m.logger, slog.LevelInfo, "chat_discovery_result", provider, "discover",
		slog.String("result", "selection_required"), slog.String("reason", string(core.ChatReasonSelectionRequired)), slog.Int("candidate_count", len(values)))
	return true
}

// acceptDiscovery присоединяет только активную исходную привязку к фактическому общему каналу.
func (m *Manager) acceptDiscovery(ctx context.Context, member *managedSource, channel string, started *time.Time) {
	if !m.lockSourceAdmission(member.ctx, member) {
		return
	}
	// provider сохраняет площадку принятой привязки перед снятием блокировки.
	provider := member.value.Provider
	member.discovery = nil
	member.channelID = channel
	member.status.BroadcastAt = started
	m.attachReaderLocked(member)
	m.mu.Unlock()
	diagnostic.Event(ctx, m.logger, slog.LevelInfo, "chat_discovery_result", provider, "discover",
		slog.String("result", "discovered"), slog.String("channel_id", channel))
}

// BroadcastChoices возвращает независимую копию текущих вариантов исходного источника в этом запуске.
func (m *Manager) BroadcastChoices(ctx context.Context, session core.RuntimeSessionFence, sourceID core.ID) (BroadcastChoices, error) {
	if ctx == nil || sourceID == "" {
		return BroadcastChoices{}, core.ErrInvalid
	}
	if ctx.Err() != nil {
		return BroadcastChoices{}, ctx.Err()
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	// member содержит актуальное поколение исходного YouTube-источника.
	member := m.broadcastMemberLocked(session, sourceID)
	if member == nil {
		return BroadcastChoices{}, core.ErrStale
	}
	return copyBroadcastChoices(member), nil
}

// BroadcastChoicesForSession возвращает ограниченный набор для публичной Session ID.
// Поколение родителя и его публикация проверяются внутри Manager.
func (m *Manager) BroadcastChoicesForSession(ctx context.Context, sessionID, sourceID core.ID) (BroadcastChoices, error) {
	// choices получает результат только после проверки точного оперативного источника.
	var choices BroadcastChoices
	// err сообщает о неизвестном Source, устаревшем выборе или отмене запроса.
	err := m.withBroadcastSession(ctx, sessionID, sourceID, func(member *managedSource) error {
		choices = copyBroadcastChoices(member)
		return nil
	})
	return choices, err
}

// SelectBroadcastForSession принимает выбор для публичной Session ID при совпадении
// конфигурационной ревизии, поколения обнаружения и видео из актуального набора.
func (m *Manager) SelectBroadcastForSession(ctx context.Context, sessionID, sourceID core.ID, revision, generation uint64, videoID string) error {
	if revision == 0 || generation == 0 || !validDiscoveryID(videoID) {
		return core.ErrInvalid
	}
	// Callback применяет выбор под действующим допуском участника.
	return m.withBroadcastSession(ctx, sessionID, sourceID, func(member *managedSource) error {
		return selectBroadcastLocked(member, revision, generation, videoID)
	})
}

// withBroadcastSession отличает неизвестный Source от устаревшей RAM-привязки.
// Конфигурационное чтение выполняется до Manager.mu. Под блокировкой сверяются
// прочитанная ревизия, действующий владелец сессии и хотя бы один опубликованный выход.
func (m *Manager) withBroadcastSession(ctx context.Context, sessionID, sourceID core.ID, use func(*managedSource) error) error {
	if !validDiscoveryID(string(sessionID)) || !validDiscoveryID(string(sourceID)) {
		return core.ErrInvalid
	}
	// operation удерживает Store, finish освобождает учёт Manager, err сообщает об отказе запроса.
	operation, finish, err := m.beginOperation(ctx)
	if err != nil {
		return err
	}
	defer finish()
	// source содержит актуальную сохранённую ревизию, err отличает отсутствующий источник от сбоя.
	source, err := m.service.GetChatSource(operation, sourceID)
	if err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	// session проверяется по публичному ID и точному действующему владельцу публикации.
	for _, session := range m.sessions {
		if session.fence.SessionID != sessionID {
			continue
		}
		// member соответствует Source, который ещё ожидает выбор из текущего набора.
		member := session.members[sourceID]
		if member != nil && member.value.Revision == source.Revision && member.discovery != nil &&
			operation.Err() == nil && m.currentDiscoveryLocked(operation, member) && operation.Err() == nil {
			return use(member)
		}
	}
	if err = operation.Err(); err != nil {
		return err
	}
	return core.ErrStale
}

// copyBroadcastChoices копирует проверенные варианты вместе с указателями времени.
func copyBroadcastChoices(member *managedSource) BroadcastChoices {
	// values содержит независимую копию набора обнаружения.
	values, _ := boundedBroadcasts(member.discovery.values, ^uint64(0))
	return BroadcastChoices{
		Session: member.session.fence, SourceID: member.value.ID, SourceRevision: member.value.Revision,
		DiscoveryGeneration: member.discovery.generation, Broadcasts: values,
	}
}

// SelectBroadcast принимает одно видео, только если все удостоверения относятся к текущему набору.
func (m *Manager) SelectBroadcast(ctx context.Context, selection core.ChatBroadcastSelection) error {
	if ctx == nil || selection.SourceID == "" || selection.SourceRevision == 0 || selection.DiscoveryGeneration == 0 || !validDiscoveryID(selection.VideoID) {
		return core.ErrInvalid
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	// member относится к точному RUNNING-родителю и ещё ожидает первый выбор текущего набора.
	member := m.broadcastMemberLocked(selection.Session, selection.SourceID)
	return selectBroadcastLocked(member, selection.SourceRevision, selection.DiscoveryGeneration, selection.VideoID)
}

// selectBroadcastLocked передаёт только видео текущего набора и гасит поколение после единственного выбора.
func selectBroadcastLocked(member *managedSource, revision, generation uint64, videoID string) error {
	if member == nil || member.value.Revision != revision || member.discovery.generation != generation {
		return core.ErrStale
	}
	// value сверяется с исходным набором, выданным именно текущим обнаружением.
	for _, value := range member.discovery.values {
		if value.VideoID == videoID {
			member.discovery = nil
			member.selection <- value
			return nil
		}
	}
	return core.ErrStale
}

// broadcastMemberLocked находит текущего участника точного запуска, ожидающего выбор YouTube.
func (m *Manager) broadcastMemberLocked(fence core.RuntimeSessionFence, sourceID core.ID) *managedSource {
	// session может отличаться эпохой родителя даже при совпадении долговечного удостоверения.
	for _, session := range m.sessions {
		if session.fence != fence {
			continue
		}
		// member принимает выбор только для ещё актуального поколения обнаружения.
		member := session.members[sourceID]
		if member != nil && member.discovery != nil && m.currentDiscoveryLocked(member.ctx, member) {
			return member
		}
	}
	return nil
}

// retrySchedule ограничивает попытки одним обработчиком, скользящим окном и верхней задержкой.
type retrySchedule struct {
	// limits содержит настройки окна и исходной задержки.
	limits core.ChatLimits
	// attempts содержит только отметки внутри скользящего окна.
	attempts []time.Time
	// backoff растёт до настроенного максимума после последовательных временных отказов.
	backoff time.Duration
	// logger принимает решение о задержке. provider и operation определяют владельца попыток.
	logger    *slog.Logger
	provider  core.ChatProvider
	operation string
}

// newRetrySchedule начинает отдельный бюджет попыток владельца обнаружения или чтения.
func newRetrySchedule(manager *Manager, provider core.ChatProvider, operation string) *retrySchedule {
	return &retrySchedule{limits: manager.limits, backoff: manager.limits.ReconnectMinBackoff,
		logger: manager.logger, provider: provider, operation: operation}
}

// waitForSlot ждёт освобождения места в скользящем окне. У владельца только одна горутина,
// поэтому время попытки можно учесть позже, при получении допуска к Credentials.
func (r *retrySchedule) waitForSlot(ctx context.Context) bool {
	for ctx.Err() == nil {
		// now задаёт границу текущего окна.
		now := time.Now()
		// expired считает отброшенный префикс уже вышедших из окна попыток.
		expired := 0
		for expired < len(r.attempts) && !r.attempts[expired].Add(r.limits.ReconnectWindow).After(now) {
			expired++
		}
		r.attempts = slices.Delete(r.attempts, 0, expired)
		if len(r.attempts) < r.limits.ReconnectAttempts {
			return true
		}
		// delay отсчитывает остаток времени до выхода самой старой попытки из окна.
		delay := time.Until(r.nextSlotAt())
		logChatRetry(ctx, r.logger, r.provider, r.operation, "sliding_window", string(core.ChatReasonLimit), delay, 0)
		if !waitRetry(ctx, delay) {
			return false
		}
	}
	return false
}

// nextSlotAt возвращает время освобождения места в окне. Нулевое время означает,
// что число записанных попыток ниже предела. Истёкшие отметки дают срок в прошлом.
func (r *retrySchedule) nextSlotAt() time.Time {
	// first определяет отметку, после выхода которой в окне останется место.
	first := len(r.attempts) - r.limits.ReconnectAttempts
	if first < 0 {
		return time.Time{}
	}
	return r.attempts[first].Add(r.limits.ReconnectWindow)
}

// recordStart учитывает попытку в момент допуска. Ожидание сверки и мутации до допуска
// может занять целое окно и не должно сдвигать отметку фактически начатой попытки.
func (r *retrySchedule) recordStart() { r.attempts = append(r.attempts, time.Now()) }

// resetBackoff восстанавливает исходную задержку после подтверждённой подписки.
func (r *retrySchedule) resetBackoff() { r.backoff = r.limits.ReconnectMinBackoff }

// wait вычисляет задержку с разбросом и нижней границей floor. При обнаружении
// эта граница учитывает ограничения адаптера, в том числе местный темп поиска.
// ctx ограничивает ожидание, reason связывает вычисление с причиной предыдущего результата.
func (r *retrySchedule) wait(ctx context.Context, reason string, floor time.Duration) bool {
	// room удерживает задержку с разбросом в пределах заданного максимума, delay применяется к этой попытке.
	room := min(r.backoff/4, r.limits.ReconnectMaxBackoff-r.backoff)
	delay := r.backoff
	if room > 0 {
		delay += time.Duration(rand.Int64N(int64(room)))
	}
	r.backoff += min(r.backoff, r.limits.ReconnectMaxBackoff-r.backoff)
	delay = max(delay, floor)
	logChatRetry(ctx, r.logger, r.provider, r.operation, "backoff", reason, delay, floor)
	return waitRetry(ctx, delay)
}

// waitRetry освобождает таймер при окончании задержки либо отмене владельца.
func waitRetry(ctx context.Context, delay time.Duration) bool {
	// timer представляет текущий отменяемый интервал ожидания.
	timer := time.NewTimer(max(delay, 0))
	defer timer.Stop()
	select {
	case <-timer.C:
		return ctx.Err() == nil
	case <-ctx.Done():
		return false
	}
}

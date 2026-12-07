package rtmp

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/GregoryGost/gost-restreamer/internal/core"
	"github.com/GregoryGost/gost-restreamer/internal/media"
	"github.com/GregoryGost/gost-restreamer/internal/media/codec"
	"github.com/bluenviron/gortmplib"
	"github.com/bluenviron/gortmplib/pkg/amf0"
	"github.com/bluenviron/gortmplib/pkg/message"
)

// RouteResolver явно сопоставляет URL публикации со Stream и постоянным ключом.
type RouteResolver func(*url.URL) (core.ID, string, error)

// FeedResolver возвращает фактический Router владельца Session. Функция выполняется
// вне RuntimeAuthority и не должна создавать Session или заменять её состояние в core.
type FeedResolver func(core.Session) (*media.Router, error)

// AdmissionResolver выбирает или запускает Session для авторизованной публикации и ждёт
// её готовый Router в пределах ctx. Принятая Session сохраняется после отмены ctx.
type AdmissionResolver func(context.Context, core.ID, string) (core.Session, *media.Router, error)

// Options задаёт ограничения входящих соединений и зависимости проверки, маршрутизации и
// журналирования публикаций.
type Options struct {
	// Limits задаёт бюджеты и сроки входящих соединений.
	Limits Limits
	// Core проверяет Stream, ключ публикации, активную Session и точный RuntimeLease.
	Core *core.Service
	// Route сопоставляет URL входящей публикации с Stream и постоянным ключом.
	Route RouteResolver
	// Feed возвращает маршрутизатор действующей сессии для допуска публикации.
	Feed FeedResolver
	// Admit при наличии связывает публикацию с автозапуском Manager вместо строгого Feed.
	Admit AdmissionResolver
	// AdmissionTimeout ограничивает допуск от publish до ActivateOBSFor при заданном Admit.
	// Приложение вычисляет его из существующих сроков Session и записи ingress.
	AdmissionTimeout time.Duration
	// Logger при наличии записывает исходы соединений и сведения активированной публикации.
	Logger *slog.Logger
}

// Result сообщает фактический исход соединения без блокировки его завершения.
type Result struct { /* Err содержит фактическую причину завершения обслуженного соединения либо nil. */
	Err error
}

// Server владеет принятыми соединениями и присоединяет их при Shutdown.
// Канал Results ограничен числом соединений; потери видны через DroppedResults.
type Server struct {
	// opts хранит проверенные зависимости и ограничения сервера.
	opts Options
	// mu защищает активные соединения, слушатели и начало остановки.
	mu sync.Mutex
	// active хранит зарегистрированные соединения и действия их остановки до возврата handle.
	active map[net.Conn]*obsConnection
	// listeners содержит слушатели, закрываемые сервером при остановке.
	listeners map[net.Listener]struct{}
	// stopping запрещает регистрацию новых слушателей и соединений после начала Shutdown.
	stopping bool
	// changed закрывается при завершении соединения или слушателя для пробуждения ожиданий.
	changed chan struct{}
	// results содержит ограниченную очередь исходов обслуженных соединений.
	results chan Result
	// dropped атомарно считает результаты, не попавшие в заполненный канал results.
	dropped atomic.Uint64
}

// NewServer проверяет зависимости и бюджеты opts до первого сетевого выделения ресурсов.
// Без Admit требуется строгий Feed; автозапуск требует положительный AdmissionTimeout.
func NewServer(opts Options) (*Server, error) {
	// err сообщает о некорректных бюджетах входящего сервера до выделения ресурсов.
	if err := opts.Limits.ValidateIngress(); err != nil {
		return nil, err
	}
	if opts.Core == nil || opts.Route == nil || (opts.Feed == nil && opts.Admit == nil) || (opts.Admit != nil && opts.AdmissionTimeout <= 0) {
		return nil, core.ErrInvalid
	}
	return &Server{opts: opts, active: make(map[net.Conn]*obsConnection), listeners: make(map[net.Listener]struct{}), changed: make(chan struct{}), results: make(chan Result, opts.Limits.MaxConnections)}, nil
}

// Results возвращает ограниченный канал исходов соединений; заполнение канала учитывается через
// DroppedResults.
func (s *Server) Results() <-chan Result { return s.results }

// DroppedResults возвращает число исходов соединений, пропущенных из-за заполненного Results.
func (s *Server) DroppedResults() uint64 { return s.dropped.Load() }

// ConventionalRoute является явно выбираемым соглашением /<streamID>/<key>.
// Схема не назначает маршрут реального развёртывания приложения.
func ConventionalRoute(u *url.URL) (core.ID, string, error) {
	if u == nil || u.RawQuery != "" || u.Fragment != "" || u.User != nil {
		return "", "", core.ErrInvalid
	}
	// parts содержит две части условного маршрута: идентификатор Stream и постоянный ключ.
	parts := strings.Split(strings.TrimPrefix(u.Path, "/"), "/")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" || parts[0] == "." || parts[0] == ".." {
		return "", "", core.ErrInvalid
	}
	return core.ID(parts[0]), parts[1], nil
}

// Пробуждает ожидания завершения соединений и создаёт следующий канал уведомления при удерживаемой
// s.mu.
func (s *Server) signalLocked() { close(s.changed); s.changed = make(chan struct{}) }

// Serve принимает только локально переданный слушатель и владеет его закрытием.
// Отмена ctx инициирует Shutdown; ошибка слушателя также присоединяет соединения.
func (s *Server) Serve(ctx context.Context, l net.Listener) error {
	if l == nil {
		return core.ErrInvalid
	}
	s.mu.Lock()
	if s.stopping {
		s.mu.Unlock()
		_ = l.Close()
		return core.ErrClosed
	}
	s.listeners[l] = struct{}{}
	s.mu.Unlock()
	// watchDone останавливает наблюдение контекста при выходе Serve.
	watchDone := make(chan struct{})
	// watchExit закрывается после выхода наблюдателя контекста Serve.
	watchExit := make(chan struct{})
	go func() {
		// Закрывает слушатель при отмене контекста Serve и закрывает watchExit при выходе.

		defer close(watchExit)
		select {
		case <-ctx.Done():
			_ = l.Close()
		case <-watchDone:
		}
	}()
	defer func() {
		// Останавливает наблюдение контекста, ждёт его выхода, закрывает слушатель и удаляет его из учёта
		// сервера.

		close(watchDone)
		<-watchExit
		_ = l.Close()
		s.mu.Lock()
		delete(s.listeners, l)
		s.signalLocked()
		s.mu.Unlock()
	}()
	for {
		// conn содержит очередное принятое соединение. err сообщает об отказе Accept.
		conn, err := l.Accept()
		if err != nil {
			// shutdownCtx ограничивает остановку сервера после отказа слушателя. cancel
			// освобождает срок.
			shutdownCtx, cancel := context.WithTimeout(context.Background(), s.opts.Limits.ShutdownTimeout)
			// stopErr содержит результат присоединения соединений после отказа слушателя.
			stopErr := s.Shutdown(shutdownCtx)
			cancel()
			if ctx.Err() != nil {
				return errors.Join(ctx.Err(), stopErr)
			}
			return errors.Join(err, stopErr)
		}
		// handlerCtx ограничивает время жизни обработчика. registered хранит сокет и действие его
		// остановки. err сообщает об отказе регистрации.
		handlerCtx, registered, err := s.register(ctx, conn)
		if err != nil {
			_ = conn.Close()
			s.report(err)
			continue
		}
		go func() {
			// Обслуживает зарегистрированное соединение; закрытие, учёт и сообщение результата выполняет handle.
			_ = s.handle(handlerCtx, registered)
		}()
	}
}

// Публикует исход соединения без ожидания читателя; при заполненном канале увеличивает счётчик
// пропусков.
func (s *Server) report(err error) {
	select {
	case s.results <- Result{Err: err}:
	default:
		s.dropped.Add(1)
	}
}

// Под блокировкой проверяет остановку, предел соединений и отсутствие повторной регистрации, затем
// принимает conn во владение Server и возвращает запись соединения и дочерний контекст ctx,
// отменяемый Shutdown.
func (s *Server) register(ctx context.Context, conn net.Conn) (context.Context, *obsConnection, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stopping {
		return nil, nil, core.ErrClosed
	}
	if uint64(len(s.active)) >= uint64(s.opts.Limits.MaxConnections) {
		return nil, nil, ErrLimit
	}
	// exists показывает, было ли соединение уже зарегистрировано этим сервером.
	if _, exists := s.active[conn]; exists {
		return nil, nil, core.ErrInvalid
	}
	// lifetime наследует ctx; cancel регистрируется под той же mu, что и stopping,
	// поэтому Shutdown не может пропустить отмену принятого обработчика.
	lifetime, cancel := context.WithCancel(ctx)
	// registered даёт всем путям остановки одно действие закрытия и сохраняет его исход.
	registered := &obsConnection{conn: conn, cancel: cancel, closeDone: make(chan struct{})}
	s.active[conn] = registered
	return lifetime, registered, nil
}

// Handle синхронно обслуживает и закрывает одно соединение. Предел соединений
// общий с Serve; вызывающий владеет горутиной, если запускает Handle асинхронно.
func (s *Server) Handle(ctx context.Context, conn net.Conn) error {
	if conn == nil {
		return core.ErrInvalid
	}
	// lifetime ограничивает обработчик контекстом ctx и явной остановкой Server;
	// registered содержит принятое соединение. err сообщает об отказе регистрации.
	lifetime, registered, err := s.register(ctx, conn)
	if err != nil {
		_ = conn.Close()
		return err
	}
	return s.handle(lifetime, registered)
}

// Обслуживает зарегистрированное соединение: ограничивает запуск, проверяет публикацию через core и
// передаёт сообщения только внутри действующего RuntimeLease. ctx ограничивает время жизни
// registered. Отмена или отзыв закрывают сокет. При выходе обработчик фиксирует причину завершения
// до собственного отзыва и ждёт наблюдателей. result объединяет ошибку обработки и ошибку отзыва,
// передаётся в Result.Err и возвращается из Handle.
func (s *Server) handle(ctx context.Context, registered *obsConnection) (result error) {
	// conn обозначает принятый сокет, через который обработчик ведёт обмен RTMP.
	conn := registered.conn
	// connectionID связывает записи одного сокета до назначения RuntimeLease.
	var connectionID string
	if s.opts.Logger != nil {
		connectionID = rand.Text()
	}
	// startedAt, admissionAt и admittedAt сохраняют границы согласования для вывода после завершения
	// сетевых шагов. Нулевое время допуска означает, что соединение не дошло до соответствующего этапа.
	startedAt := time.Now()
	var admissionAt, admittedAt time.Time
	// handshakeLogged отмечает, что этапы уже записаны до начала медиапередачи.
	handshakeLogged := false
	// phase накапливает последний начатый этап, чтобы итог показывал место отказа.
	phase := "handshake"
	// streamID и sessionID накапливают известные идентификаторы для записи о завершении.
	var streamID, sessionID core.ID
	// lease хранит только успешно активированный допуск, чтобы при выходе отозвать ровно его.
	var lease *core.RuntimeLease
	// leaseWatchDone останавливает наблюдение допуска. leaseWatchExit подтверждает выход его
	// наблюдателя. Каналы появляются только после активации.
	var leaseWatchDone, leaseWatchExit chan struct{}
	// executionEnd сохраняет известную причину отказа операции с контекстом или допуском.
	executionEnd := obsConnectionError
	// closed останавливает наблюдателя контекста после завершения обработки соединения.
	closed := make(chan struct{})
	// watchExit закрывается после выхода наблюдателя контекста соединения.
	watchExit := make(chan struct{})
	go func() {
		// Закрывает соединение при отмене контекста обработки и сообщает о своём выходе через watchExit.

		defer close(watchExit)
		select {
		case <-ctx.Done():
			registered.beginClose(obsServiceStop)
		case <-closed:
		}
	}()
	defer func() {
		// Учитывает исход обработчика отдельно от отзыва допуска и закрытия сокета, ждёт
		// наблюдателей, публикует результат и удаляет соединение из активного учёта.
		// executionErr хранит причину завершения обработки до попыток освобождения ресурсов.
		executionErr := result
		// reason определяется до собственного отзыва допуска, который также будит наблюдателя.
		reason := registered.completion(executionErr, executionEnd)
		// cleanupErr сохраняет ошибки освобождения ресурсов для журнала.
		var cleanupErr error
		// leaseID заполняется только после активации конкретной публикации.
		var leaseID core.ID
		if lease != nil {
			leaseID = lease.ID()
			// cleanupCtx ограничивает независимый отзыв допуска. cancel освобождает его срок.
			cleanupCtx, cancel := context.WithTimeout(context.Background(), s.opts.Limits.ShutdownTimeout)
			// revokeErr сохраняет исход точного отзыва для Result.Err и записи в журнал.
			revokeErr := lease.Revoke(cleanupCtx)
			cancel()
			result = errors.Join(result, revokeErr)
			if revokeErr != nil {
				cleanupErr = fmt.Errorf("отзыв допуска OBS: %w", revokeErr)
			}
			close(leaseWatchDone)
			<-leaseWatchExit
		}
		registered.beginClose(obsConnectionError)
		close(closed)
		<-watchExit
		<-registered.closeDone
		// closeErr сообщает об исходе закрытия, начатого наблюдателем, Shutdown или самим обработчиком.
		if closeErr := registered.closeErr; closeErr != nil && !obsErrorCausedBy(closeErr, net.ErrClosed) {
			cleanupErr = errors.Join(cleanupErr, fmt.Errorf("закрытие соединения OBS: %w", closeErr))
		}
		s.report(result)
		if !handshakeLogged {
			s.logOBSHandshake(ctx, connectionID, streamID, sessionID, startedAt, admissionAt, admittedAt)
		}
		s.logOBSConnection(reason, executionErr, cleanupErr, connectionID, phase, streamID, sessionID, leaseID)
		s.mu.Lock()
		registered.cancel()
		delete(s.active, conn)
		s.signalLocked()
		s.mu.Unlock()
	}()
	// wire ограничивает поток байтов перед передачей RTMP-библиотеке. err сообщает о некорректном
	// резерве соединения.
	wire, err := newWireConn(conn, s.opts.Limits)
	if err != nil {
		return err
	}
	wire.startupDeadline = time.Now().Add(s.opts.Limits.HandshakeTimeout)
	if err = conn.SetDeadline(wire.startupDeadline); err != nil {
		return err
	}
	// rc выполняет серверное согласование и типизированный разбор сообщений поверх ограничителя.
	rc := gortmplib.ServerConn{RW: wire}
	if err = rc.Initialize(); err != nil {
		return fmt.Errorf("RTMP Initialize: %w", err)
	}
	phase = "publish_request"
	if err = rc.AcceptConn(); err != nil {
		return fmt.Errorf("RTMP AcceptConn: %w", err)
	}
	if !rc.Publish {
		return core.ErrNotReady
	}
	// streamID содержит выбранный маршрутом Stream. key содержит отдельный постоянный ключ
	// публикации.
	streamID, key, err := s.opts.Route(rc.URL)
	if err != nil {
		return err
	}
	// После publish автозапуск получает отдельный срок от сетевого согласования.
	if s.opts.Admit != nil {
		wire.startupDeadline = time.Now().Add(s.opts.AdmissionTimeout)
	}
	// callerDeadline сохраняет более ранний срок владельца соединения; bounded показывает его наличие.
	if callerDeadline, bounded := ctx.Deadline(); bounded && callerDeadline.Before(wire.startupDeadline) {
		wire.startupDeadline = callerDeadline
	}
	// admissionCtx ограничивает только выбор Session, сетевое принятие и активацию;
	// cancelAdmission освобождает его таймер и не прекращает активный медиапоток.
	admissionCtx, cancelAdmission := context.WithDeadline(ctx, wire.startupDeadline)
	defer cancelAdmission()
	if err = conn.SetDeadline(wire.startupDeadline); err != nil {
		return err
	}
	phase = "admission"
	admissionAt = time.Now()
	// session фиксирует разрешённый запуск; router принадлежит именно этому запуску.
	session, router, err := s.admit(admissionCtx, streamID, key)
	sessionID = session.ID
	if err != nil {
		executionEnd = obsContextEnd(ctx, err)
		_ = rc.RejectAction()
		return err
	}
	if router == nil {
		return core.ErrNotReady
	}
	admittedAt = time.Now()
	phase = "publish_confirm"
	if err = rc.AcceptAction(); err != nil {
		return fmt.Errorf("RTMP AcceptAction: %w", err)
	}
	// adapter хранит состояние кодеков и шкалы текущего допуска входящей публикации.
	adapter := publication{router: router, wire: wire}
	// fence сохраняет точную идентичность разрешённой Session для повторной проверки при активации.
	fence := core.RuntimeSessionFence{SessionID: session.ID, Incarnation: session.Incarnation, Lifecycle: session.Lifecycle}
	phase = "activation"
	lease, err = s.opts.Core.ActivateOBSFor(admissionCtx, fence, streamID, key, func(lease *core.RuntimeLease) (func(), error) {
		// Создаёт источник маршрутизатора для выданного допуска OBS, связывает наблюдения с ID допуска и
		// возвращает действие отзыва.

		// err принимает результат создания нового источника маршрутизатора при установке
		// допуска.
		var err error
		adapter.source, err = router.BeginSource()
		if err != nil {
			return nil, err
		}
		adapter.publicationID = lease.ID()
		router.BeginPublication(lease.ID())
		return func() {
			// Завершает наблюдения публикации данного допуска и отключает текущий источник adapter, включая
			// источник после смены конфигурации.
			router.EndPublication(lease.ID())
			_ = adapter.source.Disconnect()
		}, nil
	})
	if err != nil {
		executionEnd = obsContextEnd(ctx, err)
		return err
	}
	cancelAdmission()
	leaseWatchDone = make(chan struct{})
	leaseWatchExit = make(chan struct{})
	go func() {
		// Закрывает соединение после отзыва допуска OBS и закрывает leaseWatchExit при выходе.

		defer close(leaseWatchExit)
		select {
		case <-lease.Done():
			registered.beginClose(obsLeaseRetired)
		case <-leaseWatchDone:
		}
	}()
	phase = "media"
	// err сохраняет исход снятия срока согласования до синхронного вывода событий.
	err = conn.SetDeadline(time.Time{})
	wire.startupDeadline = time.Time{}
	s.logOBSHandshake(ctx, connectionID, streamID, sessionID, startedAt, admissionAt, admittedAt)
	handshakeLogged = true
	if s.opts.Logger != nil {
		s.opts.Logger.InfoContext(ctx, "obs_publication", "component", "rtmp", "operation", "activate",
			"obs_connection_id", connectionID, "stream_id", streamID, "session_id", session.ID, "lease_id", lease.ID(),
			"url", rc.URL.String(), "publication_key", key)
	}
	if err != nil {
		return err
	}
	for {
		// msg содержит очередное типизированное сообщение RTMP. err сообщает об отказе чтения
		// или разбора.
		msg, err := wire.readMessage(rc.Read)
		if err != nil {
			return err
		}
		adapter.receivedAt = time.Now()
		// processed показывает, что допуск разрешил передачу сообщения адаптеру.
		processed := false
		if err = lease.Do(ctx, func() error {
			// Обрабатывает принятое сообщение через adapter в пределах проверки действующего допуска OBS.
			processed = true
			return adapter.message(msg)
		}); err != nil {
			if !processed {
				if err == core.ErrStale || err == core.ErrClosed {
					executionEnd = obsLeaseRetired
				} else {
					executionEnd = obsContextEnd(ctx, err)
				}
			}
			return err
		}
	}
}

// Shutdown запрещает новые соединения, отменяет их обработчики, закрывает собственные сокеты и ждёт их
// завершения. Истечение ctx оставляет незавершённую очистку наблюдаемой повторным вызовом.
func (s *Server) Shutdown(ctx context.Context) error {
	s.mu.Lock()
	s.stopping = true
	// conns сохраняет снимок активных записей соединений для закрытия вне блокировки.
	conns := make([]*obsConnection, 0, len(s.active))
	// c обозначает соединение, обработчик которого отменяется до ожидания и закрытия сокетов,
	// включая ожидание Manager без сетевого чтения.
	for _, c := range s.active {
		c.cancel()
		conns = append(conns, c)
	}
	// listeners сохраняет снимок принадлежащих серверу слушателей для закрытия вне блокировки.
	listeners := make([]net.Listener, 0, len(s.listeners))
	// l обозначает слушатель при создании снимка остановки.
	for l := range s.listeners {
		listeners = append(listeners, l)
	}
	s.mu.Unlock()
	// l обозначает слушатель, закрываемый при Shutdown.
	for _, l := range listeners {
		_ = l.Close()
	}
	// c обозначает активное соединение, закрываемое при Shutdown.
	for _, c := range conns {
		c.beginClose(obsServiceStop)
	}
	for {
		s.mu.Lock()
		// empty показывает, завершилась ли обработка всех зарегистрированных соединений.
		empty := len(s.active) == 0
		// changed сохраняет текущий канал уведомления до снятия блокировки и ожидания.
		changed := s.changed
		s.mu.Unlock()
		if empty {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-changed:
		}
	}
}

// publication переводит AV1/HEVC/VP9 и поддержанное аудио текущего допуска OBS в пакеты маршрутизатора.
type publication struct {
	// publicationID связывает входные измерения с точным RuntimeLease публикации.
	publicationID core.ID
	// receivedAt сохраняет время получения текущего сообщения для учёта подтверждённого видео.
	receivedAt time.Time
	// router содержит маршрутизатор разрешённой сессии.
	router *media.Router
	// source содержит текущий допуск источника, заменяемый при границе конфигурации.
	source *media.Source
	// wire предоставляет исходные байты последней конфигурации до преобразований библиотеки.
	wire *wireConn
	// av1c хранит исходный video codec record без транспортного префикса и FullBox.
	// asc хранит согласованные аудиозаголовки: исходный ASC либо описание нового аудиокодека.
	av1c, asc []byte
	// audioCodec различает текущую аудиопоследовательность; пустое значение сохраняет прежний AAC путь.
	audioCodec core.Codec
	// audioPending хранит проверенные исходные заголовки до уточнения по первой AU.
	// У MP3/AC3 он пуст; факт начатой последовательности хранится отдельно в audioCodec.
	audioPending []byte
	// opusSkipPending требует потребить первую полную AU120отсчётов последовательности с preSkip120.
	// Изменение готовности видео или источника не меняет этот признак.
	opusSkipPending bool
	// videoCodec выбирает семантику текущих видеозаголовков; ноль сохраняет прежнее AV1 начало.
	videoCodec core.Codec
	// hdrState проверяет устойчивость codec metadata отдельно от заменяемого colorInfo.
	hdrState codec.HDRState
	// override хранит единственный полный colorInfo и не сбрасывается одним SequenceStart.
	override colorOverride
	// description сохраняет проверенную последовательность AV1 и подтверждённые между TU сведения.
	description av1Description
	// vp9 сохраняет reference geometry между key/inter AU одной record-конфигурации.
	vp9 codec.VP9Description
	// hevc сохраняет только parser context: недостающие PS извлекаются из первого AU,
	// исходный hvcC в av1c и публикуемых CodecConfig никогда не подменяется derived record.
	hevc codec.HEVCDescription
	// hevcReady отмечает достаточность private parameter sets для разбора последующих pictures.
	hevcReady bool
	// video содержит действующую видеоконфигурацию. audio содержит действующую аудиоконфигурацию.
	video, audio media.CodecConfig
	// videoRevision считает принятые video records и HDR boundaries.
	// audioRevision считает настоящие начала аудиопоследовательностей.
	videoRevision, audioRevision uint64
	// fps сохраняет проверенную частоту кадров из метаданных.
	fps core.FrameRate
	// ready показывает наличие согласованной пары конфигураций после независимого видеостарта.
	ready bool
	// clock задаёт общую точную частоту отсчётов в секунду для обеих дорожек.
	clock uint32
	// videoDuration содержит длительность кадра в отсчётах clock. audioDuration содержит
	// длительность 1024 аудиосэмплов в тех же отсчётах.
	videoDuration, audioDuration int64
	// videoTime сохраняет последнюю входную миллисекундную метку видео. audioTime сохраняет
	// последнюю метку аудио.
	videoTime, audioTime time.Duration
	// hasVideoTime отмечает установленную предыдущую видеометку. hasAudioTime отмечает установленную
	// предыдущую аудиометку.
	hasVideoTime, hasAudioTime bool
}

// Разбирает msg текущей публикации: обновляет конфигурации и metadata либо передаёт AU;
// завершение последовательности и неподдержанные формы возвращают ошибку.
func (p *publication) message(msg message.Message) error {
	// m содержит текущее RTMP-сообщение в распознанной конкретной форме.
	switch m := msg.(type) {
	case *message.DataAMF0:
		return p.metadata(m.Payload)
	case *message.VideoExMetadata:
		if !ingestVideoFourCC(m.FourCC) {
			return ErrCodec
		}
		return p.videoMetadata(m.Payload)
	case *message.VideoExSequenceStart:
		return p.videoConfig(m.FourCC)
	case *message.Audio:
		if m.Codec != message.CodecMPEG4Audio || m.AACType != message.AudioAACTypeConfig && p.audioCodec != "" && p.audioCodec != core.CodecAAC {
			return ErrCodec
		}
		if m.AACType == message.AudioAACTypeConfig {
			return p.audioConfig(2)
		}
		return p.audioPacket(m.DTS, m.AU)
	case *message.AudioExSequenceStart:
		if m.FourCC != message.FourCCMP4A {
			return p.audioBindingConfig(m.FourCC)
		}
		return p.audioConfig(5)
	case *message.AudioExCodedFrames:
		// selected связывает внешний FourCC с активной аудиопоследовательностью.
		selected := ingestAudioCodec(m.FourCC)
		if selected == "" || selected != p.audioCodec && (selected != core.CodecAAC || p.audioCodec != "") {
			return ErrCodec
		}
		return p.audioPacket(m.DTS, m.Payload)
	case *message.VideoExCodedFrames:
		if !ingestVideoFourCC(m.FourCC) || p.videoCodec != "" && ingestCodec(m.FourCC) != p.videoCodec {
			return ErrCodec
		}
		return p.videoPacketCTS(m.DTS, m.PTSDelta, m.Payload)
	case *message.VideoExFramesX:
		if m.FourCC != message.FourCCHEVC || p.videoCodec != core.CodecHEVC {
			return fmt.Errorf("%w: CodedFramesX поддержан только для HEVC", ErrCodec)
		}
		return p.videoPacketCTS(m.DTS, 0, m.Payload)
	case *message.VideoExSequenceEnd, *message.AudioExSequenceEnd:
		return errOBSSequenceEnd
	case *message.Video, *message.AudioExMultitrack, *message.VideoExMultitrack:
		return ErrCodec
	}
	return nil
}

// Извлекает ASC после заданного префикса, проверяет AAC-LC и отзывает готовый источник перед новой
// ревизией; повторный старт ждёт согласованного видео.
func (p *publication) audioConfig(offset int) error {
	// raw ссылается на исходное сообщение аудиоконфигурации до удаления префикса.
	raw := p.wire.lastConfig
	if len(raw) <= offset {
		return ErrCodec
	}
	// f содержит фактический AAC-формат ASC. err сообщает об отказе разбора.
	f, err := AudioFormatASC(raw[offset:])
	if err != nil {
		return err
	}
	if err = p.invalidate(); err != nil {
		return err
	}
	p.audioRevision++
	p.audio, err = media.NewCodecConfig(media.CodecConfigInfo{Track: media.TrackAudio, SourceEpoch: p.source.Epoch(), Revision: p.audioRevision, TimeBase: media.TimeBase{Numerator: 1, Denominator: 1000}, Audio: f}, raw[offset:])
	if err != nil {
		return err
	}
	p.asc = append([]byte(nil), raw[offset:]...)
	p.audioCodec = core.CodecAAC
	p.audioPending = nil
	p.opusSkipPending = false
	p.ready = false
	return nil
}

// videoPacket передаёт AU без смещения времени показа через общий проверенный путь приёма.
// Равные PTS/DTS обязательны для AV1/VP9; HEVC с отдельным CTS использует videoPacketCTS.
func (p *publication) videoPacket(t time.Duration, tu []byte) error {
	return p.videoPacketCTS(t, 0, tu)
}

// videoPacketCTS проверяет фактический AU и сохраняет signed HEVC CTS в общей шкале.
// Смена effective HDR даже при прежних заголовках отзывает выдачи до публикации затронутого видео.
func (p *publication) videoPacketCTS(t, composition time.Duration, tu []byte) error {
	// err сообщает о некорректной или уменьшившейся входной метке видео.
	if err := p.timestamp(t, true); err != nil {
		return err
	}
	if len(p.av1c) == 0 {
		return nil
	}
	// f содержит подтверждённый формат TU либо пока неполное описание. key показывает независимость
	// по сжатым данным. err сообщает о повреждении или нехватке сведений.
	f, key, err := p.inspectVideo(tu)
	if err == nil || errors.Is(err, ErrUnready) {
		if f.Codec == "" {
			f.Codec = p.videoCodec
			if f.Codec == "" {
				f.Codec = core.CodecAV1
			}
		}
		// receivedAt выбирает сохранённое время получения сообщения либо текущее время при его
		// отсутствии.
		receivedAt := p.receivedAt
		if receivedAt.IsZero() {
			receivedAt = time.Now()
		}
		p.router.ObserveIngressAt(p.publicationID, media.TrackVideo, uint64(len(tu)), f, core.AudioFormat{}, receivedAt)
	}
	if errors.Is(err, ErrUnready) {
		if p.ready && (p.videoCodec == core.CodecVP9 || p.videoCodec == core.CodecHEVC) {
			return err
		}
		return nil
	}
	if err != nil {
		return err
	}
	if composition%time.Millisecond != 0 || composition < -(1<<23)*time.Millisecond || composition > ((1<<23)-1)*time.Millisecond || f.Codec != core.CodecHEVC && composition != 0 {
		return codec.ErrTiming
	}
	if !p.ready && !key {
		return nil
	}
	// hdr содержит codec snapshot текущего AU, затем заменяется полным состоянием после colorInfo.
	var hdr media.HDRMetadata
	if hdrVideo(f) || f.Codec == core.CodecHEVC || f.Codec == core.CodecVP9 || p.override.active {
		hdr, err = p.hdrState.Observe(f.Codec, p.av1c, tu, key)
		if err != nil {
			return err
		}
	}
	f, hdr, err = p.override.apply(f, hdr)
	if err != nil {
		return err
	}
	if p.ready && (p.video.Info().HDR != hdr || !sameIngestVideo(p.video.Info().Video, f)) {
		if err = p.invalidate(); err != nil {
			return err
		}
		if p.videoRevision == ^uint64(0) {
			return ErrLimit
		}
		p.videoRevision++
	}
	if len(p.asc) == 0 {
		return nil
	}
	if p.videoRevision == 0 {
		return ErrCodec
	}
	// config содержит видеоконфигурацию для фактического формата до назначения общей точной шкалы.
	config, err := media.NewCodecConfig(media.CodecConfigInfo{Track: media.TrackVideo, SourceEpoch: p.source.Epoch(), Revision: p.videoRevision, TimeBase: media.TimeBase{Numerator: 1, Denominator: 1000}, Video: f, HDR: hdr}, p.av1c)
	if err != nil {
		return err
	}
	if !p.ready {
		if !key {
			return nil
		}
		// scale содержит общую частоту отсчётов. videoDuration содержит точную длительность
		// видеокадра. audioDuration содержит точную длительность AAC-единицы. err сообщает о
		// непредставимой общей шкале.
		scale, videoDuration, audioDuration, err := ingestClock(f.FrameRate, p.audio.Info().Audio.SampleRateHz)
		if err != nil {
			return err
		}
		// vi содержит описание видеоконфигурации для замены миллисекундной шкалы на точную
		// общую.
		vi := config.Info()
		vi.TimeBase = media.TimeBase{Numerator: 1, Denominator: scale}
		config, err = media.NewCodecConfig(vi, p.av1c)
		if err != nil {
			return err
		}
		// ai содержит описание аудиоконфигурации для назначения той же общей шкалы.
		ai := p.audio.Info()
		ai.TimeBase = vi.TimeBase
		p.audio, err = media.NewCodecConfig(ai, p.asc)
		if err != nil {
			return err
		}
		if err = p.source.UpdateConfigs(config, p.audio); err != nil {
			return err
		}
		p.video = config
		p.clock = scale
		p.videoDuration = videoDuration
		p.audioDuration = audioDuration
		p.ready = true
	}
	// AV1/VP9 CodedFrames несут единственную метку T; HEVC передаёт отдельный signed CTS.
	// Общая шкала точно сохраняет обе сетевые метки без восстановления отсутствующего DTS.
	// ticks содержит исходную RTMP-метку видео, точно выраженную в отсчётах общей шкалы.
	ticks := int64(t/time.Millisecond) * int64(p.clock/1000)
	// packet содержит исходный AU с общей шкалой, исходным signed CTS и проверенной независимостью.
	packet, err := media.NewPacket(media.PacketInfo{PTS: ticks + int64(composition/time.Millisecond)*int64(p.clock/1000), DTS: ticks, DurationTicks: p.videoDuration, Keyframe: key}, p.video, tu)
	if err != nil {
		return err
	}
	return p.source.Publish(packet)
}

// audioPacket проверяет метку t и передаёт au по фактическому кодеку текущей аудиопоследовательности.
// AAC сохраняет прежнюю длительность1024отсчёта и ожидание видео; новые привязки проверяются отдельно.
func (p *publication) audioPacket(t time.Duration, au []byte) error {
	if p.audioCodec != "" && p.audioCodec != core.CodecAAC {
		return p.audioBindingPacket(t, au)
	}
	// err сообщает о некорректной или уменьшившейся входной метке аудио.
	if err := p.timestamp(t, false); err != nil {
		return err
	}
	if len(p.asc) > 0 && codec.ValidateAACAU(p.asc, au) == nil {
		p.router.ObserveIngress(p.publicationID, media.TrackAudio, uint64(len(au)), core.VideoFormat{}, p.audio.Info().Audio)
	}
	if !p.ready {
		return nil
	}
	// ticks содержит исходную RTMP-метку аудио в отсчётах общей шкалы.
	ticks := int64(t/time.Millisecond) * int64(p.clock/1000)
	// packet содержит исходную AAC AU с равными PTS/DTS и длительностью 1024 сэмпла. err сообщает об
	// отказе создания.
	packet, err := media.NewPacket(media.PacketInfo{PTS: ticks, DTS: ticks, DurationTicks: p.audioDuration}, p.audio, au)
	if err != nil {
		return err
	}
	return p.source.Publish(packet)
}

// Проверяет целую неотрицательную миллисекундную метку в диапазоне uint32 и неубывание отдельно для
// каждой дорожки; нарушение возвращает ErrDTSRegression.
func (p *publication) timestamp(t time.Duration, video bool) error {
	// last указывает на последнюю метку выбранной дорожки. has указывает на признак её наличия.
	last, has := &p.audioTime, &p.hasAudioTime
	if video {
		last, has = &p.videoTime, &p.hasVideoTime
	}
	if t < 0 || t > time.Duration(^uint32(0))*time.Millisecond || t%time.Millisecond != 0 || (*has && t < *last) {
		return media.ErrDTSRegression
	}
	*last = t
	*has = true
	return nil
}

// invalidate создаёт явную границу конфигурации до приёма новых пакетов.
// Вызывается только под lease.Do; функция отзыва всегда видит последний Source этого допуска.
func (p *publication) invalidate() error {
	if !p.ready {
		return nil
	}
	// source содержит новый сегмент маршрутизатора на границе конфигурации. err сообщает об отказе
	// его создания.
	source, err := p.router.BeginSource()
	if err != nil {
		return err
	}
	p.source = source
	p.ready = false
	p.hasAudioTime = false
	p.hasVideoTime = false
	if len(p.asc) > 0 {
		// info содержит прежнее описание аудио для переноса на новый SourceEpoch.
		info := p.audio.Info()
		info.SourceEpoch = source.Epoch()
		p.audio, err = media.NewCodecConfig(info, p.asc)
		if err != nil {
			return err
		}
	}
	return nil
}

// Принимает framerate из onMetaData в Object либо ECMAArray, включая @setDataFrame; некорректный тип
// или изменение установленной частоты возвращают ErrCodec.
func (p *publication) metadata(data amf0.Data) error {
	if len(data) == 0 {
		return nil
	}
	// start задаёт позицию имени onMetaData после необязательного @setDataFrame.
	start := 0
	// v содержит возможное строковое имя обёртки. ok подтверждает строковый тип.
	if v, ok := data[0].(string); ok && v == "@setDataFrame" {
		start = 1
	}
	if len(data) <= start+1 {
		return nil
	}
	// name содержит имя сообщения метаданных. ok подтверждает строковый тип.
	name, ok := data[start].(string)
	if !ok || name != "onMetaData" {
		return nil
	}
	// object принимает AMF Object либо ECMAArray с метаданными.
	var object amf0.Object
	// m содержит распознанную форму объекта метаданных.
	switch m := data[start+1].(type) {
	case amf0.Object:
		object = m
	case amf0.ECMAArray:
		object = amf0.Object(m)
	default:
		return ErrCodec
	}
	// v содержит значение поля framerate. ok показывает присутствие поля.
	if v, ok := object.Get("framerate"); ok {
		// n содержит числовой FPS. ok подтверждает числовой тип значения.
		n, ok := v.(float64)
		if !ok {
			return ErrCodec
		}
		// rate содержит проверенное рациональное представление FPS. err сообщает о
		// неподдержанном или непредставимом значении.
		rate, err := metadataFrameRate(n)
		if err != nil {
			return err
		}
		if p.fps.Validate() == nil && !p.fps.Equal(rate) {
			return fmt.Errorf("%w: framerate изменился", ErrCodec)
		}
		p.fps = rate
	}
	return nil
}

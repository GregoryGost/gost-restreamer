package rtmp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/url"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GregoryGost/gost-restreamer/internal/core"
	"github.com/GregoryGost/gost-restreamer/internal/media"
	"github.com/GregoryGost/gost-restreamer/internal/monitoring/logging"
	"github.com/bluenviron/gortmplib"
)

// publicationCloseGate позволяет остановить обработчик после начала закрытия его соединения.
// Контролируется только первое физическое закрытие.
type publicationCloseGate struct {
	// Conn содержит исключительно тестовое соединение локального издателя.
	net.Conn
	// started отмечает первый вызов Close.
	started atomic.Bool
	// closing сообщает, что обработка уже дошла до закрытия сокета.
	closing chan struct{}
	// release разрешает первому Close вернуть результат.
	release chan struct{}
	// completed отмечает возврат первого физического закрытия в обработчик.
	completed atomic.Bool
}

// Close закрывает сокет и возвращает его ошибку. Первый вызов ждёт release перед возвратом.
func (c *publicationCloseGate) Close() error {
	// first отличает первый вызов, err содержит исход закрытия сокета.
	first := !c.started.Swap(true)
	err := c.Conn.Close()
	if first {
		if c.release != nil {
			close(c.closing)
			<-c.release
		}
		c.completed.Store(true)
	}
	return err
}

// publicationLogWriter представляет получателя JSON, который может проверять состояние ресурсов
// синхронно с записью.
type publicationLogWriter func([]byte) (int, error)

// Write передаёт p в обработчик проверки writer и возвращает его результат журналу.
func (writer publicationLogWriter) Write(p []byte) (int, error) { return writer(p) }

// TestOBSAdmissionCompletesBeforeDiagnosticWrite удерживает вывод успешного допуска.
// Клиент уже должен получить Publish.Start, а Router должен наблюдать действующую публикацию.
func TestOBSAdmissionCompletesBeforeDiagnosticWrite(t *testing.T) {
	// f содержит настоящую SQLite, работающую Session и её маршрутизатор.
	f := newIngestFixture(t)
	// ctx ограничивает сценарий, cancel прерывает обработку и освобождает его срок.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	// writing передаёт JSON успешного допуска до возврата Write, released разрешает этот возврат.
	writing, released := make(chan map[string]any, 1), make(chan struct{})
	// release освобождает получателя журнала ровно один раз, включая аварийный выход.
	release := sync.OnceFunc(func() {
		// Разрешает возврат задержанного Write.
		close(released)
	})
	// sink передаёт штатный INFO через действующий обработчик. err сообщает об отказах сценария.
	sink, err := logging.New(logging.Config{Level: slog.LevelInfo}, publicationLogWriter(func(p []byte) (int, error) {
		// Выбирает подтверждённый допуск в JSON-строке p и удерживает вывод до проверок клиента и Router.
		// record содержит одну разобранную строку журнала, err сообщает об ошибке её декодирования.
		var record map[string]any
		if err := json.Unmarshal(p, &record); err != nil {
			return 0, err
		}
		if record["msg"] == "obs_admission" && record["outcome"] == "admitted" {
			select {
			case writing <- record:
			default:
				return 0, io.ErrShortWrite
			}
			<-released
		}
		return len(p), nil
	}), io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	// server обслуживает одну реальную публикацию с прежними сроками согласования.
	server, err := NewServer(Options{Limits: testLimits(), Core: f.svc, Route: ConventionalRoute, Logger: sink.Logger(), Feed: func(core.Session) (*media.Router, error) {
		// Возвращает Router единственной авторизованной Session.
		return f.router, nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	// serverConn и clientConn передают настоящий протокол внутри процесса без слушателя TCP.
	serverConn, clientConn := net.Pipe()
	// handled подтверждает выход Server.Handle. initialized передаёт результат ожидания Publish.Start.
	handled, initialized := make(chan struct{}), make(chan error, 1)
	// clientDone подтверждает выход горутины клиента независимо от чтения initialized.
	clientDone := make(chan struct{})
	// client выполняет штатный RTMP-обмен до подтверждения публикации.
	client := &gortmplib.Client{
		URL:     &url.URL{Scheme: "rtmp", Host: "localhost", Path: "/" + string(f.stream.ID), Fragment: f.stream.PublicationKey},
		Publish: true,
		DialContext: func(context.Context, string, string) (net.Conn, error) {
			// Возвращает уже соединённый конец принадлежащего тесту транспорта.
			return clientConn, nil
		},
	}
	t.Cleanup(func() {
		// Освобождает барьер и оба конца транспорта, затем присоединяет обработчик и клиент до закрытия JSON-получателя.
		release()
		_ = clientConn.Close()
		_ = serverConn.Close()
		// cleanup задаёт независимый срок присоединения, stop освобождает таймер.
		cleanup, stop := context.WithTimeout(context.Background(), 2*time.Second)
		defer stop()
		select {
		case <-handled:
		case <-cleanup.Done():
			t.Error("обработчик не вернулся после закрытия сокетов и освобождения вывода")
		}
		select {
		case <-clientDone:
		case <-cleanup.Done():
			t.Error("клиент не вернулся после закрытия сокета")
		}
		// err сообщает об ошибке физического вывода или его незавершённом закрытии.
		if err := sink.Close(cleanup); err != nil {
			t.Error(err)
		}
	})
	go func() {
		// Обслуживает тестовый сокет и подтверждает возврат после отзыва публикации.
		defer close(handled)
		_ = server.Handle(ctx, serverConn)
	}()
	go func() {
		// Выполняет настоящий обмен RTMP и сообщает, получил ли клиент подтверждение.
		defer close(clientDone)
		initialized <- client.Initialize(ctx)
	}()
	select {
	// record связывает пойманную запись с тем же потоком и запуском, что использует клиент.
	case record := <-writing:
		if record["level"] != "INFO" || record["stream_id"] != string(f.stream.ID) || record["session_id"] != string(f.session.SessionID) {
			t.Fatalf("неверная принадлежность допуска: %v", record)
		}
	case <-ctx.Done():
		t.Fatal("журнал не получил подтверждённый допуск OBS")
	}
	// ingress читает состояние Router, пока получатель журнала удерживает запись успешного допуска.
	ingress := f.router.IngressSnapshot()
	if !ingress.Connected || ingress.PublicationID == "" {
		t.Fatalf("вывод начался до активации публикации: %+v", ingress)
	}
	select {
	// err показывает, что настоящий клиент завершил Publish.Start до освобождения вывода.
	case err := <-initialized:
		if err != nil {
			t.Fatalf("клиент не получил подтверждение во время занятого вывода: %v", err)
		}
	case <-ctx.Done():
		t.Fatal("занятый вывод задержал Publish.Start клиента")
	}
	release()
}

// TestPublicationTerminationLogging проверяет записи штатного окончания, самопроизвольного EOF,
// остановки входного сервера, отзыва допуска и ошибки очистки. В отдельном сценарии остановка
// входа начинается после обнаружения ошибки соединения.
func TestPublicationTerminationLogging(t *testing.T) {
	// tc содержит событие, которым завершается проверяемая публикация, и ожидаемый журнал.
	for _, tc := range []struct {
		// reason содержит машинно-читаемую причину завершения.
		reason string
		// level задаёт ожидаемый уровень JSON-записи и определяет её поток вывода.
		level string
		// raceStop включает остановку сервера после начала завершения из-за EOF.
		raceStop bool
		// malformed завершает обработку нарушением медиапротокола вместо EOF.
		malformed bool
	}{
		{reason: "sequence_end", level: "INFO"},
		{reason: "connection_error", level: "ERROR"},
		{reason: "connection_error", level: "ERROR", raceStop: true},
		{reason: "connection_error", level: "ERROR", malformed: true},
		{reason: "service_stop", level: "DEBUG"},
		{reason: "lease_retired", level: "DEBUG"},
		{reason: "cleanup_error", level: "ERROR"},
	} {
		// name отличает позднюю остановку от обычного EOF в имени подтеста.
		name := tc.reason
		if tc.raceStop {
			name += "_before_stop"
		}
		if tc.malformed {
			name += "_malformed_media"
		}
		t.Run(name, func(t *testing.T) {
			// Пропускает настоящие RTMP-сообщения через Server.Handle и проверяет результат после его выхода.

			// ctx ограничивает сценарий; cancel останавливает все ожидания при выходе.
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			// f содержит временную SQLite, работающую Session и её маршрутизатор.
			f := newIngestFixture(t)
			// stdout и stderr независимо накапливают записи разных уровней.
			var stdout, stderr bytes.Buffer
			// closeGate наблюдает физическое закрытие и задерживает его в сценарии позднего Shutdown.
			closeGate := &publicationCloseGate{}
			// delivered позволяет проверить отзыв наблюдавшейся доставки в момент записи SequenceEnd.
			var delivered atomic.Pointer[media.Delivery]
			// loggedEarly отмечает запись SequenceEnd до закрытия соединения либо отзыва источника.
			loggedEarly := false
			// activatedLease содержит идентификатор допуска из журнала активации.
			var activatedLease string
			// startedConnection, admittedConnection и activatedConnection связывают проверяемые этапы одного сокета.
			var startedConnection, admittedConnection, activatedConnection string
			// sink предоставляет действующий JSON-обработчик, err сообщает об отказах сценария.
			sink, err := logging.New(logging.Config{Level: slog.LevelDebug}, publicationLogWriter(func(p []byte) (int, error) {
				// Запоминает допуск и проверяет состояние ресурсов в момент записи SequenceEnd.
				// record содержит имя события и идентификатор допуска из текущей записи.
				var record struct {
					// Event различает активацию и завершение соединения.
					Event string `json:"msg"`
					// LeaseID связывает события одного допуска публикации.
					LeaseID string `json:"lease_id"`
					// ConnectionID связывает записи сокета ещё до появления допуска.
					ConnectionID string `json:"obs_connection_id"`
					// Outcome различает начало и подтверждённый итог допуска.
					Outcome string `json:"outcome"`
				}
				// err сообщает об отказе разбора JSON перед сохранением строки.
				if err := json.Unmarshal(p, &record); err != nil {
					return 0, err
				}
				switch {
				case record.Event == "obs_connection_started":
					startedConnection = record.ConnectionID
				case record.Event == "obs_admission" && record.Outcome == "admitted":
					admittedConnection = record.ConnectionID
				case record.Event == "obs_publication":
					activatedConnection, activatedLease = record.ConnectionID, record.LeaseID
				}
				if tc.reason == "sequence_end" && record.Event == "obs_connection" {
					// current указывает на доставку, выданную до отправки SequenceEnd.
					current := delivered.Load()
					loggedEarly = !closeGate.completed.Load() || current == nil || current.IsCurrent()
				}
				return stdout.Write(p)
			}), &stderr)
			if err != nil {
				t.Fatal(err)
			}
			// server принимает только проверяемое соединение публикации.
			server, err := NewServer(Options{Limits: testLimits(), Core: f.svc, Route: ConventionalRoute, Logger: sink.Logger(), Feed: func(core.Session) (*media.Router, error) {
				// Возвращает маршрутизатор единственной Session из изолированной фикстуры.
				return f.router, nil
			}})
			if err != nil {
				t.Fatal(err)
			}
			// sub предоставляет доказательство фактической доставки до завершения публикации.
			sub := newSubscription(t, f.router)
			// serverConn и clientConn передают RTMP через одну пару локальных TCP-сокетов.
			serverConn, clientConn := publicationLoggingTCPPair(t, ctx)
			closeGate.Conn = serverConn
			// releaseClose освобождает задержанное закрытие при штатном или аварийном выходе.
			releaseClose := func() { /* Для обычного сокета освобождать барьер не требуется. */
			}
			if tc.raceStop {
				closeGate.closing, closeGate.release = make(chan struct{}), make(chan struct{})
				releaseClose = sync.OnceFunc(func() {
					// Разрешает закрытию сокета завершиться при явном освобождении или очистке теста.
					close(closeGate.release)
				})
			}
			// handled закрывается только после всех отложенных действий Handle. handleErr хранит их результат.
			handled := make(chan struct{})
			var handleErr error
			go func() {
				// Обслуживает публикацию целиком, публикует исход и сигнализирует фактическое завершение.
				handleErr = server.Handle(ctx, closeGate)
				close(handled)
			}()
			t.Cleanup(func() {
				// Освобождает тестовые сокеты и барьер, затем ожидает возврата обработчика перед закрытием журнала.
				releaseClose()
				_ = clientConn.Close()
				_ = serverConn.Close()
				// cleanup ограничивает ожидание реального завершения. stop освобождает таймер.
				cleanup, stop := context.WithTimeout(context.Background(), 2*time.Second)
				defer stop()
				waitPublicationLoggingSignal(t, cleanup, handled)
				// err сообщает об ошибке журналирования при освобождении обработчика.
				if err := sink.Close(cleanup); err != nil {
					t.Error(err)
				}
			})
			// client выполняет библиотечное согласование и посылает медиапакеты в тестовый сокет.
			client := &gortmplib.Client{URL: &url.URL{Scheme: "rtmp", Host: "localhost:1935", Path: "/" + string(f.stream.ID), Fragment: f.stream.PublicationKey}, Publish: true,
				DialContext: func(context.Context, string, string) (net.Conn, error) {
					// Возвращает уже соединённый локальный сокет.
					return clientConn, nil
				}}
			if err = client.Initialize(ctx); err != nil {
				t.Fatal(err)
			}
			sendReady(t, client, 100)
			// current хранит пакет действующего источника для проверки отзыва допуска.
			current := delivery(t, sub)
			delivered.Store(&current)
			_ = delivery(t, sub)
			switch tc.reason {
			case "sequence_end":
				writeWire(t, client, chunk0(6, 9, []byte{0x82, 'a', 'v', '0', '1'}))
			case "connection_error":
				if tc.malformed {
					writeWire(t, client, contractVideo(133, []byte{0x1a, 0}))
					break
				}
				client.Close()
				if tc.raceStop {
					waitPublicationLoggingSignal(t, ctx, closeGate.closing)
					// shutdown ограничивает ожидание уже начатого закрытия. stop позволяет прервать его
					// до освобождения барьера без задержки на таймере.
					shutdown, stop := context.WithCancel(ctx)
					defer stop()
					// stopped передаёт исход Shutdown, начатого после обнаружения EOF.
					stopped := make(chan error, 1)
					go func() {
						// Отменяет уже завершающийся обработчик и ждёт его выхода.
						stopped <- server.Shutdown(shutdown)
					}()
					waitPublicationLoggingShutdown(t, ctx, server)
					stop()
					select {
					// err подтверждает, что ожидание можно отменить при ещё занятом закрытии сокета.
					case err := <-stopped:
						if !errors.Is(err, context.Canceled) {
							t.Fatalf("Shutdown не вернул причину отмены: %v", err)
						}
					case <-ctx.Done():
						t.Fatal("Shutdown ждёт занятого закрытия сокета после отмены")
					}
					releaseClose()
				}
			case "service_stop":
				if err = server.Shutdown(ctx); err != nil {
					t.Fatal(err)
				}
			case "lease_retired":
				// replacement содержит новый допуск, заменяющий проверяемую публикацию.
				replacement, err := f.svc.ActivateOBS(ctx, f.stream.ID, f.stream.PublicationKey, func(*core.RuntimeLease) (func(), error) {
					// Допускает замену старой публикации без регистрации дополнительного медиатракта.
					return nil, nil
				})
				if err != nil {
					t.Fatal(err)
				}
				defer func() {
					// Освобождает новый допуск до закрытия тестового хранилища.
					// err сообщает об отказе отзыва нового допуска.
					if err := replacement.Revoke(ctx); err != nil {
						t.Error(err)
					}
				}()
			case "cleanup_error":
				f.store.RuntimeAuthority().Close()
			}
			waitPublicationLoggingSignal(t, ctx, handled)
			if current.IsCurrent() {
				t.Fatal("после завершения обработчика сохранён допуск источника")
			}
			if loggedEarly {
				t.Fatal("SequenceEnd записан до закрытия сокета или отзыва источника")
			}
			if tc.reason == "connection_error" && !tc.malformed && !errors.Is(handleErr, io.EOF) {
				t.Fatalf("потеряна исходная ошибка EOF: %v", handleErr)
			}
			if tc.malformed && !errors.Is(handleErr, ErrCodec) {
				t.Fatalf("потеряна исходная ошибка кодека: %v", handleErr)
			}
			if tc.reason == "cleanup_error" && !errors.Is(handleErr, core.ErrClosed) {
				t.Fatalf("потеряна ошибка отзыва допуска: %v", handleErr)
			}
			if tc.reason == "sequence_end" {
				// session содержит сохранённое состояние родительской Session после окончания публикации.
				session, err := f.svc.GetSession(ctx, f.session.SessionID)
				if err != nil || session.State != core.SessionRunning {
					t.Fatalf("SequenceEnd остановил Session: %+v %v", session, err)
				}
			}
			// infoRecords и errorRecords содержат только результаты закрытия проверяемого соединения.
			infoRecords, errorRecords := publicationTerminationRecords(t, &stdout), publicationTerminationRecords(t, &stderr)
			if len(infoRecords)+len(errorRecords) != 1 || (len(errorRecords) == 1) != (tc.level == "ERROR") {
				t.Fatalf("неверное число итоговых записей: stdout=%v stderr=%v", infoRecords, errorRecords)
			}
			// record содержит единственный итог завершения независимо от его уровня.
			record := append(infoRecords, errorRecords...)[0]
			if record["level"] != tc.level || record["reason"] != tc.reason {
				t.Fatalf("неверный итог завершения: %v", record)
			}
			if record["stream_id"] != string(f.stream.ID) || record["session_id"] != string(f.session.SessionID) || activatedLease == "" || record["lease_id"] != activatedLease {
				t.Fatalf("потеряна принадлежность итоговой записи: %v", record)
			}
			if startedConnection == "" || startedConnection != admittedConnection || startedConnection != activatedConnection ||
				startedConnection != record["obs_connection_id"] || record["phase"] != "media" {
				t.Fatalf("не связаны обработка сокета, допуск, активация и освобождение: start=%q admission=%q activation=%q итог=%v",
					startedConnection, admittedConnection, activatedConnection, record)
			}
		})
	}
}

// publicationLoggingTCPPair соединяет два сокета через временный loopback-порт, закрывает слушатель
// и возвращает пару тесту t. ctx ограничивает создание пары.
func publicationLoggingTCPPair(t *testing.T, ctx context.Context) (net.Conn, net.Conn) {
	t.Helper()
	// listener выделяет временный локальный порт, err сообщает об отказах создания пары.
	listener, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		// Освобождает временный порт после установления соединения либо отказа.
		_ = listener.Close()
	}()
	// deadline содержит предельное время принятия локального соединения.
	deadline, _ := ctx.Deadline()
	if err = listener.SetDeadline(deadline); err != nil {
		t.Fatal(err)
	}
	// client содержит подключённый сокет тестового издателя.
	client, err := new(net.Dialer).DialContext(ctx, "tcp4", listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	// server содержит парный сокет, который передаётся Server.Handle.
	server, err := listener.AcceptTCP()
	if err != nil {
		_ = client.Close()
		t.Fatal(err)
	}
	if err = client.SetDeadline(deadline); err != nil {
		_ = server.Close()
		_ = client.Close()
		t.Fatal(err)
	}
	return server, client
}

// waitPublicationLoggingShutdown ждёт начала Shutdown сервера server в пределах ctx, пока
// завершение обработчика удерживается тестом t на барьере закрытия.
func waitPublicationLoggingShutdown(t *testing.T, ctx context.Context, server *Server) {
	t.Helper()
	// tick задаёт частоту проверки признака начала остановки.
	tick := time.NewTicker(time.Millisecond)
	defer tick.Stop()
	for {
		server.mu.Lock()
		// stopping показывает, что Shutdown запретил новые подключения и отменил текущие.
		stopping := server.stopping
		server.mu.Unlock()
		if stopping {
			return
		}
		select {
		case <-tick.C:
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
}

// publicationTerminationRecords читает завершённые JSON-записи из output и возвращает только
// итоги obs_connection. Ошибка декодирования завершает тест t.
func publicationTerminationRecords(t *testing.T, output *bytes.Buffer) []map[string]any {
	t.Helper()
	// decoder читает записи выбранного выходного потока журнала.
	decoder := json.NewDecoder(output)
	// records накапливает итоговые записи в порядке вывода.
	var records []map[string]any
	for {
		// record содержит очередную независимую JSON-запись.
		var record map[string]any
		// err различает конец вывода и отказ декодирования.
		if err := decoder.Decode(&record); errors.Is(err, io.EOF) {
			return records
		} else if err != nil {
			t.Fatal(err)
		}
		if record["msg"] == "obs_connection" {
			records = append(records, record)
		}
	}
}

// waitPublicationLoggingSignal ждёт signal о завершении операции в пределах ctx, а при
// истечении срока завершает тест t.
func waitPublicationLoggingSignal(t *testing.T, ctx context.Context, signal <-chan struct{}) {
	t.Helper()
	select {
	case <-signal:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
}

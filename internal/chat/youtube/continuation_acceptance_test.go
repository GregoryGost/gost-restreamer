package youtube

import (
	"context"
	"errors"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GregoryGost/gost-restreamer/internal/core"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// TestStreamListContinuesQuietResponsesUntilEnd проверяет, как один вызов Read
// продолжает штатно завершившиеся RPC, сохраняет состояние и позицию тихого чата
// и прекращается по метке окончания. t сообщает о расхождениях на границе gRPC и Manager.
func TestStreamListContinuesQuietResponsesUntilEnd(t *testing.T) {
	// adapter направляет gRPC-вызовы этой попытки на локальный TLS-сервер.
	adapter := newYouTubeFixture(t, core.DefaultChatLimits())
	// request начинает чтение с позицией предыдущей попытки Manager.
	request := fixtureReadRequest("previous+/=")
	// calls различает последовательные вызовы и обнаруживает запрос после окончания.
	var calls atomic.Int32
	useGRPCFixture(t, adapter, func(stream grpc.ServerStream, raw []byte) error {
		// Сервер подтверждает чат, затем передаёт два тихих ответа и метку окончания.
		// deadline и ok показывают, дошёл ли до сервера срок отдельного RPC.
		deadline, ok := stream.Context().Deadline()
		// remaining оставляет запас на обработку локального транспорта и округление gRPC.
		remaining := time.Until(deadline)
		if !ok || remaining < 28*time.Second || remaining > 31*time.Second {
			t.Errorf("Сервер не получил срок RPC около 30 секунд: %s, есть срок: %t", remaining, ok)
		}
		switch calls.Add(1) {
		case 1:
			checkFixtureStreamRequest(t, stream, raw, "previous+/=")
			return stream.SendMsg(fixtureBatchWire("after-first", fixtureTextWire("first", fixtureChatID, "Первое")))
		case 2:
			checkFixtureStreamRequest(t, stream, raw, "after-first")
			return stream.SendMsg(fixtureBatchWire("after-quiet+/="))
		case 3:
			checkFixtureStreamRequest(t, stream, raw, "after-quiet+/=")
			return stream.SendMsg(fixtureBatchWire(""))
		case 4:
			checkFixtureStreamRequest(t, stream, raw, "after-quiet+/=")
			return stream.SendMsg(fixtureWireString(fixtureBatchWire("after-last",
				fixtureTextWire("last", fixtureChatID, "Последнее")), 2, fixtureStarted))
		default:
			t.Error("После метки окончания был сделан ещё один вызов StreamList")
			return status.Error(codes.Internal, "лишний вызов фикстуры")
		}
	})
	// watchdog и cancel ограничивают зависший тест и оставляют каждому RPC собственный срок.
	watchdog, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	// sink фиксирует изменения состояния, доставку и пробелы, наблюдаемые Manager.
	sink := &fixtureStreamSink{token: request.Token}
	// err показывает, что штатный EOF пережит внутри Read, а завершение не просит повтор.
	if err := adapter.Read(watchdog, request, sink); err != nil {
		t.Fatalf("Read вернулся до подтверждённого окончания чата: %v, вызовов %d", err, calls.Load())
	}
	if calls.Load() != 4 {
		t.Fatalf("Получено %d вызовов StreamList вместо четырёх", calls.Load())
	}
	// wantStatuses допускает только начальное подтверждение и подтверждённый конец.
	wantStatuses := []fixtureStreamStatus{{core.ChatConnected, core.ChatReasonNone}, {core.ChatFailed, core.ChatReasonEnded}}
	if !slices.Equal(sink.statuses, wantStatuses) || len(sink.gaps) != 0 {
		t.Fatalf("Штатное продолжение сообщило об изменении состояния или пробеле: %v, %v", sink.statuses, sink.gaps)
	}
	if len(sink.messages) != 2 || sink.messages[0].ProviderMessageID != "first" || sink.messages[1].ProviderMessageID != "last" {
		t.Fatalf("Нарушена доставка сообщений в порядке RPC: %v", sink.messages)
	}
}

// TestStreamListNetworkFailureAfterQuietContinuation проверяет передачу в Manager
// именно временного сбоя после штатного продолжения и сохранение позиции тихого чата.
// t сверяет последовательность вызовов на локальном TLS-сервере и результат Read.
func TestStreamListNetworkFailureAfterQuietContinuation(t *testing.T) {
	// adapter направляет чтение только к локальному TLS-серверу.
	adapter := newYouTubeFixture(t, core.DefaultChatLimits())
	// request начинает чтение с отличимой позицией предыдущей попытки.
	request := fixtureReadRequest("previous")
	// calls считает штатный вызов, временный сбой и любой лишний повтор.
	var calls atomic.Int32
	useGRPCFixture(t, adapter, func(stream grpc.ServerStream, raw []byte) error {
		// Сервер подтверждает тихий чат и выдаёт новое продолжение перед отказом на следующем RPC.
		if calls.Add(1) == 1 {
			checkFixtureStreamRequest(t, stream, raw, "previous")
			return stream.SendMsg(fixtureBatchWire("latest-quiet"))
		}
		checkFixtureStreamRequest(t, stream, raw, "latest-quiet")
		return status.Error(codes.Unavailable, "синтетический временный сбой")
	})
	// watchdog и cancel ограничивают ожидание, пока фикстура возвращает временный отказ.
	watchdog, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	// sink фиксирует состояние тихого чата и возможные пробелы, наблюдаемые Manager.
	sink := &fixtureStreamSink{token: request.Token}
	// retry принимает разрешение на повтор после последнего полностью обработанного ответа.
	var retry *core.ChatReadRetry
	// err показывает, что повтор нужен только после второго RPC с сетевым сбоем.
	err := adapter.Read(watchdog, request, sink)
	if !errors.As(err, &retry) || retry.ResumeToken != "latest-quiet" || calls.Load() != 2 {
		t.Fatalf("Временный сбой не передан Manager с последней позицией: %v, вызовов %d", err, calls.Load())
	}
	// wantStatuses не допускает перехода из CONNECTED до сетевого сбоя.
	wantStatuses := []fixtureStreamStatus{{core.ChatConnected, core.ChatReasonNone}, {core.ChatRetrying, core.ChatReasonNetwork}}
	if !slices.Equal(sink.statuses, wantStatuses) || len(sink.messages) != 0 || len(sink.gaps) != 0 {
		t.Fatalf("Неверный результат временного сбоя в тихом чате: статусы %v, сообщений %d, пробелы %v", sink.statuses, len(sink.messages), sink.gaps)
	}
}

// TestStreamListRetriesEOFBeforeConfirmation проверяет, что отсутствие первого
// пакета передаёт повтор в Manager и сохраняет ранее обработанную позицию.
func TestStreamListRetriesEOFBeforeConfirmation(t *testing.T) {
	// adapter открывает RPC на локальном TLS-сервере, request сохраняет предыдущую позицию.
	adapter := newYouTubeFixture(t, core.DefaultChatLimits())
	request := fixtureReadRequest("previous")
	// calls выявляет открытие следующего RPC без допуска Manager.
	var calls atomic.Int32
	useGRPCFixture(t, adapter, func(stream grpc.ServerStream, raw []byte) error {
		// Сервер завершает первый RPC с OK без пакета и останавливает любой неожиданный повтор.
		checkFixtureStreamRequest(t, stream, raw, request.ResumeToken)
		if calls.Add(1) != 1 {
			t.Error("До подтверждения подписки адаптер открыл следующий RPC без Manager")
			return status.Error(codes.Internal, "лишний вызов фикстуры")
		}
		return nil
	})
	// ctx и cancel ограничивают ожидание теста. sink фиксирует состояние до возврата Read.
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	sink := &fixtureStreamSink{token: request.Token}
	// err сообщает исход чтения. retry сохраняет указание на повтор с ранее обработанной позиции.
	err := adapter.Read(ctx, request, sink)
	var retry *core.ChatReadRetry
	if !errors.As(err, &retry) || retry.ResumeToken != request.ResumeToken || calls.Load() != 1 ||
		!slices.Equal(sink.statuses, []fixtureStreamStatus{{core.ChatRetrying, core.ChatReasonNetwork}}) {
		t.Fatalf("EOF без подтверждения не передал повтор Manager: err=%v, RPC=%d, статусы=%v", err, calls.Load(), sink.statuses)
	}
}

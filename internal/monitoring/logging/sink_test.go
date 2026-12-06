package logging

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

// blockedWriter удерживает физический Write до разрешения теста и сохраняет запись после него.
type blockedWriter struct {
	// entered сообщает о входе в физический Write.
	entered chan struct{}
	// release разрешает физической записи продолжиться.
	release chan struct{}
	// out накапливает данные после снятия блокировки.
	out bytes.Buffer
}

// Write сообщает о входе, ждёт разрешения теста и затем сохраняет переданные байты.
func (w *blockedWriter) Write(data []byte) (int, error) {
	select {
	case w.entered <- struct{}{}:
	default:
	}
	<-w.release
	return w.out.Write(data)
}

// TestSlowWriterBlocksLogCallAndKeepsPendingOwner проверяет ожидание вывода, позднее завершение
// после истечения срока и полную запись полезной нагрузки больше прежнего лимита.
func TestSlowWriterBlocksLogCallAndKeepsPendingOwner(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// В виртуальном времени тест удерживает синхронную запись и дожидается её после Close.

		// writer удерживает stdout до явного освобождения тестом.
		writer := &blockedWriter{entered: make(chan struct{}, 1), release: make(chan struct{})}
		// sink содержит синхронный журнал, а err сообщает о его проверке при создании.
		sink, err := New(Config{}, writer, io.Discard)
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			// Освобождает заблокированный Write и завершает журнал даже при ошибке проверки.
			select {
			case <-writer.release:
			default:
				close(writer.release)
			}
			_ = sink.Close(context.Background())
		}()
		// payload превышает прежний предел записи в 1 МиБ и заканчивается проверяемой строкой.
		payload := strings.Repeat("x", 1<<20) + "\nполное окончание"
		// returned подтверждает, что обычный вызов slog вернулся вызывающему коду.
		returned := make(chan struct{})
		go func() {
			// Записывает большие данные и подтверждает возврат из Log после физического Write.
			sink.Logger().Info("long_record", "payload", payload)
			close(returned)
		}()
		<-writer.entered
		synctest.Wait()
		select {
		case <-returned:
			t.Fatal("вызов журнала завершился до освобождения вывода")
		default:
		}

		// ctx задаёт срок одной попытки Close. cancel освобождает его таймер.
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		// err содержит результат ожидания удерживаемой записи до истечения срока.
		if err := sink.Close(ctx); !errors.Is(err, ErrPending) || !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("ожидание остановки при заблокированном выводе: %v", err)
		}
		select {
		case <-sink.Done():
			t.Fatal("журнал сообщил о завершении при заблокированном выводе")
		default:
		}
		sink.Logger().Info("after_close")
		close(writer.release)
		<-returned
		// err содержит итог повторного ожидания после физической записи.
		if err := sink.Close(context.Background()); err != nil {
			t.Fatal(err)
		}
		<-sink.Done()
		// record принимает единственный JSON-объект после завершения операции записи.
		var record map[string]any
		// err содержит отказ разбора целой записи. Повторный JSON-объект тоже вызовет ошибку.
		if err := json.Unmarshal(writer.out.Bytes(), &record); err != nil {
			t.Fatal(err)
		}
		if record["msg"] != "long_record" || record["payload"] != payload {
			t.Fatal("журнал изменил данные большой записи")
		}
	})
}

// failureWriter имитирует отказ физического получателя или короткую запись без явной ошибки.
type failureWriter struct {
	// short выбирает короткую запись вместо io.ErrClosedPipe.
	short bool
}

// Write имитирует короткую запись без ошибки либо отказ закрытого канала.
func (w failureWriter) Write(data []byte) (int, error) {
	if w.short {
		return len(data) - 1, nil
	}
	return 0, io.ErrClosedPipe
}

// TestWriterFailuresAndRepeatedLifecycle проверяет сохранение отказа выбранного потока для
// повторного Close и отсутствие повтора в другом потоке.
func TestWriterFailuresAndRepeatedLifecycle(t *testing.T) {
	// short задаёт вид физического отказа для повторных жизненных циклов журнала.
	for _, short := range []bool{false, true} {
		for range 3 {
			// stdout принимает возможный ошибочный повтор после отказа stderr.
			var stdout bytes.Buffer
			// sink содержит журнал с неисправным stderr, а err сообщает об отказе создания.
			sink, err := New(Config{}, &stdout, failureWriter{short: short})
			if err != nil {
				t.Fatal(err)
			}
			sink.Logger().Error("failure")
			// want задаёт ожидаемую ошибку получателя или обнаруженной короткой записи.
			want := io.ErrClosedPipe
			if short {
				want = io.ErrShortWrite
			}
			for range 2 {
				// err содержит начальный или повторный итог Close с той же ошибкой записи.
				if err := sink.Close(context.Background()); !errors.Is(err, want) {
					t.Fatalf("ошибка io.Writer потеряна: %v", err)
				}
			}
			<-sink.Done()
			if stdout.Len() != 0 {
				t.Fatal("после отказа stderr запись появилась в stdout")
			}
		}
	}
}

// TestNewRequiresBothStreams проверяет отказ создания при отсутствии stdout или stderr.
func TestNewRequiresBothStreams(t *testing.T) {
	// err содержит результат создания журнала без stdout.
	if _, err := New(Config{}, nil, io.Discard); !errors.Is(err, ErrInvalid) {
		t.Fatal(err)
	}
	// err содержит результат создания журнала без stderr.
	if _, err := New(Config{}, io.Discard, nil); !errors.Is(err, ErrInvalid) {
		t.Fatal(err)
	}
}

// TestStandardStreamsHaveOneOwnerUntilJoin проверяет единственного владельца стандартных потоков
// и повторное получение владения после подтверждённого завершения.
func TestStandardStreamsHaveOneOwnerUntilJoin(t *testing.T) {
	for range 2 {
		// sink получает стандартные потоки, а err сообщает о невозможности занять их.
		sink, err := NewStandard(Config{})
		if err != nil {
			t.Fatal(err)
		}
		// err содержит отказ зарегистрировать второго одновременного владельца.
		if _, err := NewStandard(Config{}); !errors.Is(err, ErrBusy) {
			t.Fatal("создан второй владелец стандартных потоков")
		}
		// err содержит итог завершения владельца до следующего цикла получения потоков.
		if err := sink.Close(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
}

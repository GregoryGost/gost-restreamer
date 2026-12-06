package processowner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestManagedResultIdentifiesBackendCompletionFailure проверяет отказ записи учёта ввода и вывода
// после сохранённого JOINED_RESULT. Ненулевой код целевой команды сам по себе такого отказа не даёт.
func TestManagedResultIdentifiesBackendCompletionFailure(t *testing.T) {
	// r открывает отдельный журнал с настоящим gost-process-helper, s содержит тестовую область.
	r := testRegistry(t, buildHelper(t))
	s := testScope(t, r)
	// ctx ограничивает ожидание запуска, контрольного вывода и результата процесса.
	ctx := testContext(t)
	// command выдаёт один байт и завершается с известным ненулевым кодом.
	command := Command{Binary: "/bin/sh", Args: []string{"-c", "printf x; exit 7"}, Stdout: io.Discard}
	// control хранит результат той же целевой команды при исправном журнале. err содержит ошибку выхода.
	control, err := s.Run(ctx, command)
	if err == nil || !control.Joined || control.ExitCode != 7 || control.CleanupFailed {
		t.Fatalf("исход целевой команды: %+v, %v", control, err)
	}
	// reader и writer удерживают копирование stdout в основном процессе, пока тест задаёт границу
	// размера учётной записи native-io. При отмене чтение разблокируется независимо от helper.
	reader, writer := io.Pipe()
	defer func() {
		// Закрывает обе стороны контрольного канала при любом исходе проверки.
		_ = reader.Close()
		_ = writer.Close()
	}()
	// stopRead снимает обработчик окончания ограниченного срока после завершения проверки.
	stopRead := context.AfterFunc(ctx, func() {
		// Прерывает чтение контрольного байта при отмене тестового контекста.
		_ = reader.CloseWithError(ctx.Err())
	})
	defer stopRead()
	command.Stdout = writer
	// p содержит реальный процесс, чей результат ждёт завершения копирования stdout; err сохраняет
	// отказы запуска и последующих проверок.
	p, err := s.Start(ctx, command)
	if err != nil {
		t.Fatal(err)
	}
	// ticket указывает на незавершённый учёт ввода и вывода именно этого запуска.
	var ticket *Ticket
	s.mu.Lock()
	// candidate содержит очередную активную операцию в тестовой области.
	for _, candidate := range s.tickets {
		if candidate.kind == "native-io" {
			ticket = candidate
			break
		}
	}
	s.mu.Unlock()
	if ticket == nil {
		t.Fatal("учёт вывода не зарегистрирован")
	}
	// name обозначает файл операции native-io, original сохраняет её исходную запись для восстановления.
	name := operationPath(s.id, ticket.id) + ".json"
	original, err := s.readOperation(ticket.id)
	if err != nil {
		t.Fatal(err)
	}
	// data задаёт размер сериализованной резервации, limit ограничивает размер записи в байтах.
	data, err := json.Marshal(original)
	if err != nil {
		t.Fatal(err)
	}
	limit := r.config.Limits.MaxRecordBytes
	// padded заполняет свободный бюджет RESERVED, чтобы только более длинный JOINED_RESULT
	// не уместился при завершении операции.
	padded := original
	padded.Error = strings.Repeat("x", int(limit)-len(data))
	if err = writeRecord(r.root, name, padded, limit); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		// Восстанавливает изолированную запись перед резервным закрытием области, которое повторяет
		// завершение уже вернувшейся backend-операции.
		if err := writeRecord(r.root, name, original, limit); err != nil {
			t.Error(err)
		}
	})
	// b принимает контрольный байт и тем самым разрешает возврат Wait вспомогательного процесса.
	var b [1]byte
	if _, err = io.ReadFull(reader, b[:]); err != nil || b[0] != 'x' {
		t.Fatalf("контрольный вывод: %q, %v", b, err)
	}
	// result сохраняет доказанный итог целевой команды и отдельную отметку сбоя учёта.
	result, err := p.Wait(ctx)
	if err != nil || !result.Joined || result.ExitCode != 7 || !result.CleanupFailed || !errors.Is(result.Err, ErrLimit) || errors.Is(result.Err, ErrPending) || errors.Is(result.Err, ErrUnknown) {
		t.Fatalf("исход целевой команды и учёта: %+v, %v", result, err)
	}
}

// TestManagedResultRecognizesCancelBeforeStart удерживает gate после Scope.Start до разрыва
// lifeline. Реальный helper закрывает резервирование, а Scope отделяет отмену от ошибки очистки.
func TestManagedResultRecognizesCancelBeforeStart(t *testing.T) {
	// helper указывает на настоящий бинарник, а wrapper задерживает его до закрытия lifeline.
	helper := buildHelper(t)
	wrapper := filepath.Join(t.TempDir(), "delayed-helper")
	t.Setenv("GOST_TEST_REAL_HELPER", helper)
	// script ждёт EOF на унаследованном FD 3 и передаёт этот же дескриптор настоящему helper.
	const script = "#!/bin/sh\nread -r ignored <&3\nexec \"$GOST_TEST_REAL_HELPER\" \"$@\"\n"
	// err сообщает об отказе подготовки локального вызывающего файла.
	if err := os.WriteFile(wrapper, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	// s содержит область с задерживаемым helper, ctx ограничивает ожидание результата.
	s := testScope(t, testRegistry(t, wrapper))
	ctx := testContext(t)
	// marker должен остаться отсутствующим. stderr содержит только вывод helper, если цель не запущена.
	marker := filepath.Join(t.TempDir(), "must-not-start")
	var stderr bytes.Buffer
	// p содержит зарегистрированную команду до запуска настоящего helper. err сообщает об отказе запуска.
	p, err := s.Start(ctx, Command{Binary: "/bin/touch", Args: []string{marker}, Stderr: &stderr})
	if err != nil {
		t.Fatal(err)
	}
	// gate удерживает блокировку допуска после Scope.Start и до возврата helper.
	gate, err := lockExisting(ctx, s.registry.root, scopePath(s.id)+"/gate.lock", true)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		// Освобождает тестовую блокировку до закрытия области.
		// unlockErr сообщает об отказе освобождения.
		if unlockErr := unlock(gate); unlockErr != nil {
			t.Error(unlockErr)
		}
	}()
	p.Cancel()
	// result подтверждает отозванный запуск и отсутствие ошибки физической очистки.
	result, err := p.Wait(ctx)
	if err != nil || !result.Joined || result.CleanupFailed || !errors.Is(result.Err, ErrClosed) || stderr.Len() != 0 {
		t.Fatalf("штатная отмена до запуска: %+v, %v, stderr=%q", result, err, &stderr)
	}
	// err сообщает о наличии побочного файла, который мог создать только целевой процесс.
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("целевая команда запустилась: %v", err)
	}
}

// TestManagedResultDistinguishesStartFailureFromShutdownSignal проверяет, как настоящий helper
// сохраняет разные причины одного ExitCode=-1. Ошибка запуска и сигнал имеют независимые признаки.
func TestManagedResultDistinguishesStartFailureFromShutdownSignal(t *testing.T) {
	// s содержит изолированную область с настоящим helper и его журналом.
	s := testScope(t, testRegistry(t, buildHelper(t)))
	// ctx ограничивает ожидание целевых команд.
	ctx := testContext(t)
	// missing — отсутствующий файл в принадлежащем тесту каталоге.
	missing := filepath.Join(t.TempDir(), "missing-command")
	// failed содержит результат отказа запуска. err сообщает об исходе целевой команды.
	failed, err := s.Run(ctx, Command{Binary: missing})
	if err == nil || !failed.Joined || failed.ExitCode != -1 || failed.CleanupFailed || failed.ShutdownSignal ||
		!strings.Contains(err.Error(), missing) {
		t.Fatalf("отказ запуска: %+v, %v", failed, err)
	}
	// signal выбирает штатно используемый Interrupt, принудительный Kill либо посторонний TERM.
	for _, signal := range []string{"INT", "KILL", "TERM"} {
		// result и err содержат исход процесса, который завершает себя объявленным сигналом.
		result, err := s.Run(ctx, Command{Binary: "/bin/sh", Args: []string{"-c", "kill -s \"$1\" \"$$\"", "fixture", signal}})
		if err == nil || !result.Joined || result.ExitCode != -1 || result.CleanupFailed || result.ShutdownSignal != (signal != "TERM") {
			t.Fatalf("завершение по сигналу %s: %+v, %v", signal, result, err)
		}
	}
}

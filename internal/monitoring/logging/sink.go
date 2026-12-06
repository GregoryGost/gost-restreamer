// Package logging предоставляет синхронный JSON-журнал приложения.
package logging

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"slices"
	"sync"
)

var (
	// ErrInvalid сообщает об отсутствии одного из получателей журнала.
	ErrInvalid = errors.New("неверная конфигурация журнала")
	// ErrPending сообщает, что уже начатая операция журналирования ещё не завершилась.
	ErrPending = errors.New("завершение записи журнала ещё не подтверждено")
	// ErrBusy сообщает, что стандартные потоки уже закреплены за другим журналом приложения.
	ErrBusy = errors.New("стандартные потоки журнала уже имеют владельца")
)

// standardOwner хранит право вывода приложения в стандартные потоки до завершения последней записи.
var standardOwner struct {
	// Mutex защищает занятие и освобождение стандартных потоков.
	sync.Mutex
	// active отмечает, что стандартные потоки уже закреплены за журналом.
	active bool
}

// Config задаёт минимальный уровень обычных записей журнала.
type Config struct {
	// Level фильтрует обычные записи приложения. Предупреждение выбора файла использует порог WARN.
	Level slog.Level
}

// Sink направляет JSON-записи в выходные потоки и ждёт уже начатые операции при закрытии.
// Физические получатели остаются собственностью вызывающего кода.
type Sink struct {
	// logger обслуживает обычные записи с настроенным уровнем.
	logger *slog.Logger
	// priorityLogger обслуживает обязательное предупреждение выбора конфигурационного файла.
	priorityLogger *slog.Logger
	// writeMu удерживает границу одной записи, если оба потока направлены в общий файл или канал.
	writeMu sync.Mutex
	// mu защищает закрытие журнала, число выполняемых операций и сохранённую ошибку.
	mu sync.Mutex
	// active считает выполняемые операции Handle, включая ожидающие доступа к получателю.
	active int
	// closed закрывает доступ новым операциям Handle при остановке.
	closed bool
	// done закрывается после завершения всех начатых операций и освобождения стандартных потоков.
	done chan struct{}
	// lastWriteError сохраняет последнюю ошибку записи для возврата из Close.
	lastWriteError error
	// standard отмечает журнал, который закрепил стандартные потоки через NewStandard.
	standard bool
}

// New создаёт журнал с переданными stdout и stderr. Значения уровня ниже ERROR идут в stdout,
// а остальные в stderr. Каждый вызов журнала ждёт запись целого JSON-объекта в выбранный поток.
func New(c Config, stdout, stderr io.Writer) (*Sink, error) {
	if stdout == nil || stderr == nil {
		return nil, ErrInvalid
	}
	// s хранит состояние журнала, общее для производных обработчиков обоих потоков.
	s := &Sink{done: make(chan struct{})}
	// handler связывает настроенный порог с двумя стандартными JSONHandler.
	handler := levelHandler{
		sink: s, level: c.Level,
		stdout: slog.NewJSONHandler(streamWriter{s, stdout}, nil),
		stderr: slog.NewJSONHandler(streamWriter{s, stderr}, nil),
	}
	s.logger = slog.New(handler)
	handler.level = slog.LevelWarn
	s.priorityLogger = slog.New(handler)
	return s, nil
}

// NewStandard использует os.Stdout и os.Stderr до подтверждённого завершения записей в них.
// Повторный запуск журнала в этих потоках разрешён после закрытия Done текущего владельца.
func NewStandard(c Config) (*Sink, error) {
	standardOwner.Lock()
	defer standardOwner.Unlock()
	if standardOwner.active {
		return nil, ErrBusy
	}
	// s получает стандартные потоки, а err сообщает об отсутствии одного из них.
	s, err := New(c, os.Stdout, os.Stderr)
	if err != nil {
		return nil, err
	}
	standardOwner.active = true
	s.standard = true
	return s, nil
}

// Logger возвращает журнал с настроенным уровнем фильтрации и синхронным выводом.
func (s *Sink) Logger() *slog.Logger { return s.logger }

// Done закрывается после завершения начатых операций записи и освобождения стандартных потоков.
func (s *Sink) Done() <-chan struct{} { return s.done }

// LogConfigFilePriorityWarning синхронно пишет обязательный WARN о приоритете файлов в stdout.
func (s *Sink) LogConfigFilePriorityWarning(yamlPath, ymlPath, selected string) {
	s.priorityLogger.Warn("config_file_priority", "yaml_path", yamlPath, "yml_path", ymlPath, "selected", selected)
}

// levelHandler выбирает получателя по уровню slog.Record, сохраняя структуру JSONHandler.
type levelHandler struct {
	// sink учитывает срок жизни операции и её результат независимо от выбранного потока.
	sink *Sink
	// level задаёт порог текущего экземпляра обработчика.
	level slog.Level
	// stdout кодирует записи с уровнем ниже ERROR.
	stdout slog.Handler
	// stderr кодирует записи с уровнем ERROR и выше.
	stderr slog.Handler
}

// Enabled проверяет порог до обработки значений. Отмена контекста не препятствует журналированию.
func (h levelHandler) Enabled(_ context.Context, level slog.Level) bool {
	return level >= h.level
}

// Handle учитывает операцию до сериализации и ждёт её физический результат. Производные
// обработчики разделяют время жизни Sink. Ошибку получает вызывающий Handler и сохраняет Close,
// поскольку обычные методы slog.Logger не возвращают ошибок.
func (h levelHandler) Handle(ctx context.Context, record slog.Record) (err error) {
	// s содержит журнал, который учитывает каждую операцию с начала обработки записи.
	s := h.sink
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return io.ErrClosedPipe
	}
	s.active++
	s.mu.Unlock()
	defer func() {
		// Запоминает отказ err, если он произошёл, и проверяет завершение журнала после записи.
		s.mu.Lock()
		defer s.mu.Unlock()
		if err != nil {
			s.lastWriteError = err
		}
		s.active--
		if s.closed && s.active == 0 {
			s.complete()
		}
	}()
	if record.Level >= slog.LevelError {
		return h.stderr.Handle(ctx, record)
	}
	return h.stdout.Handle(ctx, record)
}

// WithAttrs добавляет одинаковые поля к JSON-обработчикам обоих потоков. Каждый из них получает
// свой срез согласно контракту slog.Handler.
func (h levelHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	h.stdout = h.stdout.WithAttrs(slices.Clone(attrs))
	h.stderr = h.stderr.WithAttrs(attrs)
	return h
}

// WithGroup добавляет одноимённую группу полей к обоим выходам, сохраняя порог и владельца журнала.
func (h levelHandler) WithGroup(name string) slog.Handler {
	h.stdout = h.stdout.WithGroup(name)
	h.stderr = h.stderr.WithGroup(name)
	return h
}

// streamWriter передаёт сериализованную запись физическому получателю под общей блокировкой.
type streamWriter struct {
	// sink предоставляет блокировку, общую для обоих выходов.
	sink *Sink
	// out получает готовые JSON-строки выбранного потока.
	out io.Writer
}

// Write передаёт целую запись получателю одним вызовом. Короткая запись без ошибки считается
// io.ErrShortWrite, как и для других io.Writer, нарушающих контракт числа записанных байтов.
func (w streamWriter) Write(data []byte) (int, error) {
	w.sink.writeMu.Lock()
	defer w.sink.writeMu.Unlock()
	// n содержит фактически записанное число байтов, а err сообщает об отказе получателя.
	n, err := w.out.Write(data)
	if err == nil && n != len(data) {
		err = io.ErrShortWrite
	}
	return n, err
}

// Close прекращает приём новых операций и ждёт уже выполняемые записи в пределах ctx.
// При ErrPending Done остаётся открытым, а следующий Close может дождаться того же завершения.
func (s *Sink) Close(ctx context.Context) error {
	s.mu.Lock()
	if !s.closed {
		s.closed = true
		if s.active == 0 {
			s.complete()
		}
	}
	s.mu.Unlock()

	select {
	case <-s.done:
		return s.lastWriteError
	default:
	}
	select {
	case <-s.done:
		return s.lastWriteError
	case <-ctx.Done():
		return errors.Join(ErrPending, ctx.Err())
	}
}

// complete освобождает право вывода и закрывает Done. Вызывается один раз под mu после закрытия
// приёма и завершения всех операций.
func (s *Sink) complete() {
	if s.standard {
		standardOwner.Lock()
		defer standardOwner.Unlock()
		standardOwner.active = false
	}
	close(s.done)
}

// Binary сохраняет произвольные байты обратимо. JSONHandler кодирует []byte в base64.
func Binary(key string, value []byte) slog.Attr {
	return slog.Group(key, slog.String("encoding", "base64"), slog.Any("bytes", value))
}

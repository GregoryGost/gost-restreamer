package rtmp

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"sync/atomic"
	"time"

	"github.com/GregoryGost/gost-restreamer/internal/core"
)

// errOBSSequenceEnd отмечает терминальный Enhanced RTMP SequenceEnd. Причина и ErrUnready
// остаются доступны вызывающему коду, а журнал отличает эту границу от ошибок готовности кодека.
var errOBSSequenceEnd = fmt.Errorf("%w: завершение последовательности", ErrUnready)

// obsConnectionEnd различает причины завершения обработки до освобождения ресурсов.
type obsConnectionEnd uint32

const (
	// obsConnectionError обозначает ошибку, которую обработчик не связал со штатным завершением.
	obsConnectionError obsConnectionEnd = iota + 1
	// obsSequenceEnd означает, что адаптер обработал терминальный SequenceEnd.
	obsSequenceEnd
	// obsServiceStop указывает на отмену контекста обработчика или закрытие при остановке сервера.
	obsServiceStop
	// obsLeaseRetired указывает на отзыв точного допуска публикации во время обработки.
	obsLeaseRetired
)

// obsConnection хранит состояние принятого сокета, доступное обработчику и инициаторам его закрытия.
type obsConnection struct {
	// conn содержит принятый сервером сокет.
	conn net.Conn
	// cancel прерывает обработку, включая допуск публикации вне сетевого обмена.
	cancel context.CancelFunc
	// closedBy указывает первого инициатора закрытия до прерывания чтения или записи. Ноль означает
	// открытый сокет.
	closedBy atomic.Uint32
	// closeDone закрывается после возврата единственного вызова Close.
	closeDone chan struct{}
	// closeErr хранит исход Close и читается обработчиком после closeDone.
	closeErr error
}

// beginClose сохраняет причину reason и закрывает сокет при первом вызове. Повторный Shutdown
// сразу возвращается к собственному ограниченному ожиданию. Обработчик читает исход по closeDone.
func (c *obsConnection) beginClose(reason obsConnectionEnd) {
	if c.closedBy.CompareAndSwap(0, uint32(reason)) {
		c.closeErr = c.conn.Close()
		close(c.closeDone)
	}
}

// obsContextEnd распознаёт отмену ctx в ошибке операции, использовавшей этот контекст.
// Составная ошибка сохраняет уровень ERROR, поскольку может содержать самостоятельный сбой.
func obsContextEnd(ctx context.Context, err error) obsConnectionEnd {
	// ctxErr содержит ошибку контекста обработчика на момент выхода из операции.
	ctxErr := ctx.Err()
	if ctxErr != nil && obsErrorCausedBy(err, ctxErr) {
		return obsServiceStop
	}
	return obsConnectionError
}

// obsErrorCausedBy проверяет, что err является ожидаемой ошибкой cause или оборачивает её.
// Составная ошибка сохраняет все причины и не считается штатным завершением.
func obsErrorCausedBy(err, cause error) bool {
	// current содержит очередной уровень одиночной обёртки ошибки соединения.
	for current := err; current != nil; current = errors.Unwrap(current) {
		if current == cause {
			return true
		}
	}
	return false
}

// completion определяет причину завершения до собственного отзыва допуска. executionEnd
// передаёт уже установленную причину отказа операции с контекстом или допуском. Закрытие
// объясняет executionErr только при ошибке локально закрытого сокета.
func (c *obsConnection) completion(executionErr error, executionEnd obsConnectionEnd) obsConnectionEnd {
	switch {
	case executionErr == errOBSSequenceEnd:
		return obsSequenceEnd
	case executionEnd != obsConnectionError:
		return executionEnd
	}
	if obsErrorCausedBy(executionErr, net.ErrClosed) {
		// reason содержит установленную причину локального закрытия, если его начал сервер.
		if reason := obsConnectionEnd(c.closedBy.Load()); reason != 0 {
			return reason
		}
	}
	return obsConnectionError
}

// logOBSHandshake пишет наблюдения об обработке сокета и допуске после завершения шагов с общим
// дедлайном. Временные отметки описывают сетевые этапы, connectionID связывает их с итогом.
func (s *Server) logOBSHandshake(ctx context.Context, connectionID string, streamID, sessionID core.ID, startedAt, admissionAt, admittedAt time.Time) {
	if s.opts.Logger == nil {
		return
	}
	s.opts.Logger.DebugContext(ctx, "obs_connection_started", "component", "rtmp", "operation", "handle",
		"obs_connection_id", connectionID, "started_at", startedAt)
	if !admissionAt.IsZero() {
		s.opts.Logger.DebugContext(ctx, "obs_admission", "component", "rtmp", "operation", "admit",
			"outcome", "started", "obs_connection_id", connectionID, "stream_id", streamID, "started_at", admissionAt)
	}
	if !admittedAt.IsZero() {
		s.opts.Logger.InfoContext(ctx, "obs_admission", "component", "rtmp", "operation", "admit",
			"outcome", "admitted", "obs_connection_id", connectionID, "stream_id", streamID, "session_id", sessionID,
			"duration_ms", admittedAt.Sub(admissionAt).Milliseconds())
	}
}

// logOBSConnection записывает один исход обработки connectionID. phase показывает последний этап
// соединения; известные streamID, sessionID и leaseID уточняют его цель. reason описывает завершение,
// executionErr содержит ошибку обработки, cleanupErr — отказ отзыва или закрытия. Штатное
// завершение со сбоем освобождения ресурсов записывается на ERROR.
func (s *Server) logOBSConnection(reason obsConnectionEnd, executionErr, cleanupErr error, connectionID, phase string, streamID, sessionID, leaseID core.ID) {
	if s.opts.Logger == nil || executionErr == nil && cleanupErr == nil {
		return
	}
	// level содержит уровень итоговой записи с учётом освобождения ресурсов.
	level := slog.LevelError
	// label содержит стабильное значение поля reason в итоговой записи.
	label := "connection_error"
	// attrs собирает общие поля исхода, известные идентификаторы и относящиеся к уровню ошибки.
	attrs := []slog.Attr{
		slog.String("component", "rtmp"), slog.String("operation", "handle"),
		slog.String("obs_connection_id", connectionID), slog.String("phase", phase),
	}
	switch {
	case reason != obsConnectionError && cleanupErr != nil:
		label = "cleanup_error"
		attrs = append(attrs, slog.Any("error", cleanupErr))
	case reason == obsSequenceEnd:
		level, label = slog.LevelInfo, "sequence_end"
	case reason == obsServiceStop:
		level, label = slog.LevelDebug, "service_stop"
		attrs = append(attrs, slog.Any("error", executionErr))
	case reason == obsLeaseRetired:
		level, label = slog.LevelDebug, "lease_retired"
		attrs = append(attrs, slog.Any("error", executionErr))
	case phase == "admission" && cleanupErr == nil && (executionErr == core.ErrNotFound || executionErr == core.ErrNotReady):
		level, label = slog.LevelWarn, "admission_rejected"
		attrs = append(attrs, slog.Any("error", executionErr))
	default:
		attrs = append(attrs, slog.Any("error", executionErr))
		if cleanupErr != nil {
			attrs = append(attrs, slog.Any("cleanup_error", cleanupErr))
		}
	}
	attrs = append(attrs, slog.String("reason", label))
	if streamID != "" {
		attrs = append(attrs, slog.String("stream_id", string(streamID)))
	}
	if sessionID != "" {
		attrs = append(attrs, slog.String("session_id", string(sessionID)))
	}
	if leaseID != "" {
		attrs = append(attrs, slog.String("lease_id", string(leaseID)))
	}
	s.opts.Logger.LogAttrs(context.Background(), level, "obs_connection", attrs...)
}

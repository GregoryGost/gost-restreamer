package api

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/GregoryGost/gost-restreamer/internal/core"
)

// commandDiagnostic хранит доказанные поля проверенного HTTP-запроса команды и полученной квитанции.
type commandDiagnostic struct {
	// start позволяет измерить обработку команды после проверки запроса Huma.
	start time.Time
	// attrs содержит вид операции, RequestID и известные идентификаторы целей.
	attrs []slog.Attr
	// requestAttrs ограничивает подробную запись полями, известными на входе в обработчик.
	requestAttrs int
	// receipt содержит результат порта команд, доступный при выборе HTTP-ответа.
	receipt core.CommandReceipt
}

// beginCommand запоминает время получения проверенного запроса, вид операции operation,
// идентификатор requestID и цели target. Состояние из ctx хранит снимок до выбора HTTP-ответа.
func beginCommand(ctx context.Context, operation, requestID string, target ...slog.Attr) *commandDiagnostic {
	// d объединяет время начала обработки и поля текущего запроса до получения квитанции.
	d := &commandDiagnostic{start: time.Now(), attrs: append([]slog.Attr{
		slog.String("component", "api"), slog.String("operation", operation), slog.String("request_id", requestID),
	}, target...)}
	d.requestAttrs = len(d.attrs)
	// state относится к тому же вызову зарегистрированного обработчика. ok подтверждает наличие
	// состояния, установленного промежуточным обработчиком Huma.
	if state, ok := ctx.Value(apiContextKey{}).(*requestState); ok {
		state.command = d
	}
	return d
}

// response сохраняет возвращённую портом квитанцию r и формирует прежний публичный ответ.
// err передаётся обработчику ошибок API без изменений.
func (d *commandDiagnostic) response(r core.CommandReceipt, err error) (*Created[ReceiptDTO], error) {
	d.receipt = r
	return accepted(r), err
}

// operationProblem выводит подробности входящего запроса и его результат после выполнения
// операции и проверки сериализации. Время обработки измеряется до обращения к журналу.
// Код 202 относится к выдаче квитанции, чей статус может отражать результат прежнего запроса
// с тем же RequestID. Ошибка err преобразуется в безопасный публичный ответ.
func (a *API) operationProblem(ctx context.Context, err error) error {
	// state предоставляет диагностику только для обработанной команды. ok отмечает наличие состояния.
	state, ok := ctx.Value(apiContextKey{}).(*requestState)
	if !ok || state.command == nil {
		return a.problem(err)
	}
	// d хранит поля запроса и результат вызова порта команд.
	d := state.command
	// attrs дополняет входные поля известными идентификаторами квитанции и временем обработки.
	attrs := append(d.attrs, slog.Int64("duration_ms", time.Since(d.start).Milliseconds()))
	// handler принимает подробную запись с фактическим временем входа в обработчик команды.
	handler := a.config.Logger.Handler()
	if handler.Enabled(ctx, slog.LevelDebug) {
		// requested хранит исходные поля до чтения цели и получения квитанции.
		requested := slog.NewRecord(d.start, slog.LevelDebug, "api_command", 0)
		requested.AddAttrs(d.attrs[:d.requestAttrs]...)
		requested.AddAttrs(slog.String("outcome", "requested"))
		_ = handler.Handle(ctx, requested)
	}
	// r содержит возвращённую портом квитанцию, если она известна.
	r := d.receipt
	if r.ID != "" {
		attrs = append(attrs, slog.String("command_id", string(r.ID)))
	}
	if err == nil {
		if r.Status != "" {
			attrs = append(attrs, slog.String("command_status", string(r.Status)))
		}
		// field содержит идентификатор, который мог стать известен только после принятия команды.
		for _, field := range []slog.Attr{slog.String("session_id", string(r.SessionID)), slog.String("output_id", string(r.OutputID))} {
			// index ищет существующее поле исходного запроса, чтобы не повторять ключ в JSON.
			index := commandAttrIndex(attrs, field.Key)
			if field.Value.String() != "" && index < 0 {
				attrs = append(attrs, field)
			}
		}
		a.config.Logger.LogAttrs(ctx, slog.LevelInfo, "api_command", append(attrs,
			slog.String("outcome", "receipt_returned"), slog.Int("status", http.StatusAccepted))...)
		return nil
	}
	// status сохраняет HTTP-класс прежнего обработчика, а problem содержит безопасный ответ.
	status := classify(err)
	problem := diagnosticProblem(err, status)
	// reason указывает доверенную причину ответа, если она доступна.
	reason := defaultProblemCode(status)
	// trusted содержит безопасный ответ ошибки, а ok показывает, что у ответа есть доверенный
	// машиночитаемый код.
	if trusted, ok := problem.(*trustedProblem); ok {
		reason = trusted.Code
	}
	// outcome и level различают отказ запроса, его отмену и внутреннюю ошибку.
	outcome, level := "rejected", slog.LevelWarn
	switch {
	case status == http.StatusInternalServerError:
		level = slog.LevelError
	case status == http.StatusServiceUnavailable && errors.Is(err, context.Canceled):
		outcome, reason, level = "canceled", "request_canceled", slog.LevelDebug
	case status == http.StatusServiceUnavailable && errors.Is(err, context.DeadlineExceeded):
		reason = "request_deadline_exceeded"
	}
	if r.ID != "" && outcome == "rejected" {
		outcome = "receipt_unconfirmed"
	}
	a.config.Logger.LogAttrs(ctx, level, "api_command", append(attrs,
		slog.String("outcome", outcome), slog.Int("status", status), slog.String("reason", reason), slog.Any("error", err))...)
	return problem
}

// commandAttrIndex находит первое поле key в attrs либо возвращает -1, если поле ещё неизвестно.
func commandAttrIndex(attrs []slog.Attr, key string) int {
	// i задаёт позицию поля, а field содержит очередной проверяемый ключ.
	for i, field := range attrs {
		if field.Key == key {
			return i
		}
	}
	return -1
}

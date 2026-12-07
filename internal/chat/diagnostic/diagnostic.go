// Package diagnostic связывает локальные записи жизненного цикла чата с обращениями к площадке.
package diagnostic

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"runtime"
	"slices"
	"time"
	"unicode/utf8"

	"github.com/GregoryGost/gost-restreamer/internal/core"
	"github.com/GregoryGost/gost-restreamer/internal/monitoring/logging"
)

// correlationKey отделяет идентификаторы журнала от остальных значений контекста.
type correlationKey struct{}

// stageKey отделяет локальный снимок диагностических событий от полей связи.
type stageKey struct{}

// stage хранит записи одной конечной операции. Контекст со снимком передаётся
// последовательно между её шагами. Длительное чтение и циклы повторов используют
// исходный контекст или создают отдельный снимок на каждую конечную операцию.
type stage struct {
	// records содержит наблюдения в порядке получения и освобождается перед выводом.
	records []stagedRecord
	// finished разрешает повторное использование контекста после вывода без накопления новых записей.
	finished bool
}

// stagedRecord сохраняет время события, его поля и назначение вывода до завершения операции.
type stagedRecord struct {
	// ctx передаёт обработчику исходный контекст наблюдения.
	ctx context.Context
	// handler принимает запись того же журнала, который был выбран в точке наблюдения.
	handler slog.Handler
	// record содержит уже выбранный уровень, время и поля события.
	record slog.Record
}

// Stage откладывает физический вывод до вызова возвращённой функции. Если ctx
// уже несёт снимок открытой операции, следующий шаг добавляет записи в него,
// а вывод остаётся за внешним владельцем. Функция вывода идемпотентна.
func Stage(ctx context.Context) (context.Context, func()) {
	if activeStage(ctx) != nil {
		// Вложенный шаг оставляет вывод владельцу внешней операции.
		return ctx, func() {}
	}
	// snapshot принимает только записи созданной операции и её последовательных шагов.
	snapshot := new(stage)
	return context.WithValue(ctx, stageKey{}, snapshot), snapshot.flush
}

// ContinueStage связывает ctx той же операцией, что и previous, когда следующий
// шаг уже получил независимый контекст. Срок и отмена ctx сохраняются.
func ContinueStage(ctx, previous context.Context) context.Context {
	// snapshot принадлежит владельцу предыдущего шага, который выведет обе части.
	if snapshot := activeStage(previous); snapshot != nil {
		return context.WithValue(ctx, stageKey{}, snapshot)
	}
	return ctx
}

// activeStage возвращает ещё открытый снимок из ctx, если он задан.
func activeStage(ctx context.Context) *stage {
	// snapshot содержит ближайший снимок, в том числе уже выведенный.
	snapshot, _ := ctx.Value(stageKey{}).(*stage)
	if snapshot != nil && !snapshot.finished {
		return snapshot
	}
	return nil
}

// flush синхронно выводит накопленные записи. До обращения к обработчику
// закрывает снимок и снимает ссылки с контекста операции на его записи.
func (s *stage) flush() {
	// records принадлежит этому вызову и сохраняет порядок исходных наблюдений.
	records := s.records
	s.records, s.finished = nil, true
	// item передаёт одно ранее выбранное событие его обработчику.
	for _, item := range records {
		_ = item.handler.Handle(item.ctx, item.record)
	}
}

// With добавляет к контексту диагностические идентификаторы текущей операции.
// При совпадении имён более точное значение attrs заменяет унаследованное.
func With(ctx context.Context, attrs ...slog.Attr) context.Context {
	if len(attrs) == 0 {
		return ctx
	}
	// fields принадлежит новому контексту. Унаследованные записи остаются неизменными.
	fields := slices.Clone(correlation(ctx))
	// attr содержит идентификатор операции или её ресурса.
	for _, attr := range attrs {
		// i указывает на унаследованное значение того же поля, если оно было задано.
		i := slices.IndexFunc(fields, func(previous slog.Attr) bool {
			// Сопоставляет имя уже сохранённого поля с уточнением текущей операции.
			return previous.Key == attr.Key
		})
		if i >= 0 {
			fields[i] = attr
		} else {
			fields = append(fields, attr)
		}
	}
	return context.WithValue(ctx, correlationKey{}, fields)
}

// correlation возвращает снимок полей ctx, доступный только для чтения.
func correlation(ctx context.Context) []slog.Attr {
	// fields содержит идентификаторы ближайшей операции, если вызывающий передал их через With.
	fields, _ := ctx.Value(correlationKey{}).([]slog.Attr)
	return fields
}

// Event записывает диагностическое событие name для operation указанной площадки.
// Поля attrs дополняют идентификаторы контекста и передаются в местный журнал целиком.
// Если ctx несёт открытый снимок, значения должны сохраняться до его вывода.
func Event(ctx context.Context, logger *slog.Logger, level slog.Level, name string, provider core.ChatProvider, operation string, attrs ...slog.Attr) {
	if logger == nil || !logger.Enabled(ctx, level) {
		return
	}
	// fields связывает запись с компонентом, платформой и конкретной операцией.
	fields := []slog.Attr{slog.String("component", "chat"), slog.String("provider", string(provider)), slog.String("operation", operation)}
	fields = slices.Concat(fields, correlation(ctx), attrs)
	// snapshot принимает запись вместе со временем наблюдения, если вывод отложен.
	if snapshot := activeStage(ctx); snapshot != nil {
		// caller содержит адрес вызова, который обработчик может использовать как источник события.
		var caller [1]uintptr
		runtime.Callers(1, caller[:])
		// record сохраняет событие до окончания всех зависимых действий.
		record := slog.NewRecord(time.Now(), level, name, caller[0])
		record.AddAttrs(fields...)
		snapshot.records = append(snapshot.records, stagedRecord{ctx: ctx, handler: logger.Handler(), record: record})
		return
	}
	logger.LogAttrs(ctx, level, name, fields...)
}

// HTTPExchange содержит сведения о выполненном HTTP-вызове, доступные адаптеру к моменту записи.
type HTTPExchange struct {
	// Request хранит метод, URL и заголовки запроса.
	Request *http.Request
	// RequestBody содержит уже подготовленное тело запроса, если адаптер передал его журналу.
	RequestBody []byte
	// Response хранит код и заголовки фактически полученного ответа. При отсутствии ответа равен nil.
	Response *http.Response
	// ResponseBody содержит тело, целиком прочитанное в рамках действующего бюджета адаптера.
	ResponseBody []byte
	// Elapsed содержит фактическую длительность обмена на наблюдаемой границе.
	Elapsed time.Duration
	// Err содержит фактическую ошибку этой попытки, если обмен прервался.
	Err error
	// Result уточняет исход, когда адаптер уже проверил содержимое ответа.
	Result string
	// Attrs добавляет причину, задержку или другие сведения, применимые к этой операции.
	Attrs []slog.Attr
}

// HTTP записывает фактический запрос и доступный ответ на DEBUG. attempt передаёт
// только уже доступные значения, поэтому журналирование не читает сетевые тела.
func HTTP(ctx context.Context, logger *slog.Logger, provider core.ChatProvider, operation string, attempt HTTPExchange) {
	if logger == nil || !logger.Enabled(ctx, slog.LevelDebug) {
		return
	}
	// fields содержит длительность в миллисекундах и полученные сведения обмена.
	fields := []slog.Attr{slog.Float64("duration_ms", float64(attempt.Elapsed)/float64(time.Millisecond))}
	if attempt.Request != nil {
		// request сохраняет фактический маршрут с параметрами и полные значения заголовков.
		request := []slog.Attr{slog.String("method", attempt.Request.Method), slog.String("url", attempt.Request.URL.String()), slog.Any("headers", attempt.Request.Header.Clone())}
		fields = append(fields, slog.Attr{Key: "request", Value: slog.GroupValue(withBody(request, attempt.RequestBody)...)})
	}
	if attempt.Response != nil {
		// response содержит заголовки даже тогда, когда тело по контракту запроса не прочитано.
		response := []slog.Attr{slog.Any("headers", attempt.Response.Header.Clone())}
		fields = append(fields, slog.Int("http_status", attempt.Response.StatusCode),
			slog.Attr{Key: "response", Value: slog.GroupValue(withBody(response, attempt.ResponseBody)...)})
	}
	if attempt.Err != nil {
		fields = append(fields, slog.String("error", attempt.Err.Error()))
	}
	fields = append(fields, slog.String("result", httpResult(attempt)))
	Event(ctx, logger, slog.LevelDebug, "chat_provider_request", provider, operation, append(fields, attempt.Attrs...)...)
}

// withBody добавляет уже прочитанное неизменяемое тело. nil означает, что оно
// не было доступно для записи.
func withBody(fields []slog.Attr, body []byte) []slog.Attr {
	if body == nil {
		return fields
	}
	return append(fields, slog.Any("body", loggedBody(body)))
}

// loggedBody хранит байты одного ограниченного ответа до вывода журнала.
type loggedBody []byte

// LogValue преобразует тело для JSON в момент вывода, сохраняя исходные байты
// в base64 при некорректном UTF-8. Снимок операции удерживает только один вид тела.
func (body loggedBody) LogValue() slog.Value {
	if utf8.Valid(body) {
		return slog.StringValue(string(body))
	}
	return logging.Binary("body", []byte(body)).Value
}

// httpResult выбирает наблюдаемый исход HTTPExchange. Уточнение адаптера имеет
// приоритет, поскольку код HTTP не описывает проверку прикладного ответа.
func httpResult(attempt HTTPExchange) string {
	switch {
	case attempt.Result != "":
		return attempt.Result
	case errors.Is(attempt.Err, context.Canceled):
		return "canceled"
	case errors.Is(attempt.Err, context.DeadlineExceeded):
		return "timeout"
	case attempt.Err != nil || attempt.Response == nil:
		return "failed"
	case attempt.Response.StatusCode == http.StatusSwitchingProtocols:
		return "succeeded"
	case attempt.Response.StatusCode >= 200 && attempt.Response.StatusCode < 300:
		return "succeeded"
	default:
		return "rejected"
	}
}

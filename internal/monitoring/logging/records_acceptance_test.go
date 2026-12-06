package logging

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"log/slog"
	"reflect"
	"sync"
	"testing"
)

// TestRoutesConfiguredLevels проверяет разделение stdout и stderr и применение logging.level
// к обоим потокам, в том числе к журналу с общими полями и группой.
func TestRoutesConfiguredLevels(t *testing.T) {
	// threshold задаёт ожидаемый порог, включающий от одного до четырёх событий.
	for _, threshold := range []slog.Level{slog.LevelDebug, slog.LevelInfo, slog.LevelWarn, slog.LevelError} {
		t.Run(threshold.String(), func(t *testing.T) {
			// Захватывает реальные JSON-записи обоих потоков при текущем пороге.

			// stdout получает события ниже ERROR, stderr получает ошибки.
			var stdout, stderr bytes.Buffer
			// sink содержит журнал с выбранным порогом, а err сообщает о невозможности его создать.
			sink, err := New(Config{Level: threshold}, &stdout, &stderr)
			if err != nil {
				t.Fatal(err)
			}
			// logger задаёт общие внешние и вложенные поля, которые должны попасть в оба потока.
			logger := sink.Logger().With("component", "capture").WithGroup("data").With("label", "common")
			// level задаёт уровень контрольного события для проверки маршрутизации и фильтра.
			for _, level := range []slog.Level{slog.LevelDebug, slog.LevelInfo, slog.LevelWarn, slog.LevelError} {
				logger.LogAttrs(context.Background(), level, "routed", slog.String("value", level.String()))
			}
			// outRecords содержит события stdout, errRecords содержит события stderr.
			outRecords, errRecords := decodeRecords(t, &stdout), decodeRecords(t, &stderr)
			// wantOut задаёт допустимые уровни stdout в порядке исходных вызовов.
			var wantOut []string
			// level задаёт очередной уровень stdout, который сравнивается с порогом.
			for _, level := range []slog.Level{slog.LevelDebug, slog.LevelInfo, slog.LevelWarn} {
				if level >= threshold {
					wantOut = append(wantOut, level.String())
				}
			}
			if len(outRecords) != len(wantOut) || len(errRecords) != 1 {
				t.Fatalf("число записей stdout=%d stderr=%d, ожидалось %d и 1", len(outRecords), len(errRecords), len(wantOut))
			}
			// records объединяет проверенный по длине stdout и заключительное событие stderr.
			records := append(outRecords, errRecords...)
			// i связывает позицию записи в общем порядке проверки с ожидаемым уровнем want.
			for i, want := range append(wantOut, "ERROR") {
				// record содержит текущее событие, последнее всегда взято из stderr.
				record := records[i]
				// group получает вложенные поля data, а ok подтверждает наличие JSON-объекта группы.
				group, ok := record["data"].(map[string]any)
				if record["msg"] != "routed" || record["component"] != "capture" || record["level"] != want ||
					!ok || group["label"] != "common" || group["value"] != want {
					t.Fatalf("неверная JSON-запись уровня %q: %v", want, record)
				}
			}
			// err содержит результат закрытия после всех синхронных записей.
			if err := sink.Close(context.Background()); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// TestAcceptanceJSONFullValuesSurviveCallerMutation проверяет полные синтетические значения,
// группировку, поля корреляции и обратимое бинарное кодирование после возврата вызова.
func TestAcceptanceJSONFullValuesSurviveCallerMutation(t *testing.T) {
	// stdout получает обычную запись после ошибки, stderr получает вложенную диагностику.
	var stdout, stderr bytes.Buffer
	// sink содержит настоящий JSON-журнал, а err сообщает об отказе создания.
	sink, err := New(Config{}, &stdout, &stderr)
	if err != nil {
		t.Fatal(err)
	}
	// logger добавляет одинаковые поля корреляции событиям разных уровней.
	logger := sink.Logger().With("component", "ffmpeg", "stream_id", "stream", "session_id", "session", "group_id", "group", "destination_id", "destination")
	// payload содержит полный диапазон 256 байтов для проверки обратимости, в том числе байтов вне UTF-8.
	payload := make([]byte, 256)
	// i указывает позицию и ожидаемое значение проверяемого байта.
	for i := range payload {
		payload[i] = byte(i)
	}
	// original сохраняет исходные байты до разрешённой мутации буфера после возврата.
	original := bytes.Clone(payload)
	// argv содержит массив синтетических аргументов с URL, переводом строки и кавычками.
	argv := []string{"ffmpeg", "rtmps://synthetic.invalid/live?key=synthetic%2Bfull", "строка\n\"кавычки\""}
	// originalArgs сохраняет ожидаемые аргументы до изменения исходного среза.
	originalArgs := append([]string(nil), argv...)
	// token и header содержат синтетические полные значения с пунктуацией и окончанием после пробела.
	token, header := "synthetic-token:/+\"\\\nполное", "Bearer synthetic-header+/= with tail"
	// content проверяет точное сохранение управляющих символов в обычном поле JSON.
	content := "synthetic-payload\nwith\u0000tail"
	logger.WithGroup("diagnostic").LogAttrs(context.Background(), slog.LevelError, "worker_diagnostic",
		slog.String("operation", "stderr"), slog.String("token", token), slog.String("header", header),
		slog.Any("argv", argv), Binary("payload", payload), slog.String("content", content))
	clear(payload)
	argv[1] = "caller-changed"
	logger.Info("after_error", "payload", "complete-after-error")
	// outRecords содержит обычные записи, errRecords содержит диагностические ошибки.
	outRecords, errRecords := decodeRecords(t, &stdout), decodeRecords(t, &stderr)
	if len(outRecords) != 1 || outRecords[0]["msg"] != "after_error" || outRecords[0]["payload"] != "complete-after-error" || len(errRecords) != 1 || errRecords[0]["msg"] != "worker_diagnostic" {
		t.Fatal("журнал потерял событие одного из потоков")
	}
	// record содержит диагностическое событие для проверки полей корреляции.
	record := errRecords[0]
	// key задаёт проверяемое поле корреляции, want содержит его точное ожидаемое значение.
	for key, want := range map[string]string{"component": "ffmpeg", "stream_id": "stream", "session_id": "session", "group_id": "group", "destination_id": "destination", "level": "ERROR"} {
		if record[key] != want {
			t.Fatal("потеря корреляции", key)
		}
	}
	// diagnostic содержит точные значения вложенной диагностики под отдельным ключом.
	diagnostic := record["diagnostic"].(map[string]any)
	if diagnostic["token"] != token || diagnostic["header"] != header || diagnostic["content"] != content || diagnostic["operation"] != "stderr" {
		t.Fatal("изменены полные синтетические поля")
	}
	// gotArgs собирает аргументы для сравнения с исходным массивом originalArgs.
	var gotArgs []string
	// arg содержит очередной аргумент из JSON-массива диагностики.
	for _, arg := range diagnostic["argv"].([]any) {
		gotArgs = append(gotArgs, arg.(string))
	}
	if !reflect.DeepEqual(gotArgs, originalArgs) {
		t.Fatal("изменены записанные argv", gotArgs)
	}
	// raw содержит обозначение кодировки и содержимое исходных бинарных данных.
	raw := diagnostic["payload"].(map[string]any)
	// decoded содержит восстановленный диапазон байтов, а err сообщает о проблеме декодирования.
	decoded, err := base64.StdEncoding.DecodeString(raw["bytes"].(string))
	if err != nil || raw["encoding"] != "base64" || !bytes.Equal(decoded, original) {
		t.Fatal("бинарные данные необратимы", err)
	}
	// err содержит результат закрытия синхронного журнала.
	if err := sink.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
}

// TestConcurrentStreamsCanShareOneWriter проверяет целостность одновременных записей при
// перенаправлении обоих потоков в один получатель.
func TestConcurrentStreamsCanShareOneWriter(t *testing.T) {
	// output представляет один физический получатель с объединёнными stdout и stderr.
	var output bytes.Buffer
	// sink обрабатывает записи обоих потоков, а err сообщает об отказе создать журнал.
	sink, err := New(Config{}, &output, &output)
	if err != nil {
		t.Fatal(err)
	}
	// writers ждёт возврата всех тестовых вызовов журнала перед чтением объединённого вывода.
	var writers sync.WaitGroup
	// count задаёт количество сообщений, отправляемых по каждой из двух ветвей.
	const count = 32
	// i идентифицирует пару записей двух уровней.
	for i := range count {
		writers.Go(func() {
			// Синхронно пишет одну запись stdout и одну stderr с общим идентификатором пары.
			sink.Logger().Info("concurrent", "id", i)
			sink.Logger().Error("concurrent", "id", i)
		})
	}
	writers.Wait()
	// err содержит результат закрытия журнала после завершения всех тестовых писателей.
	if err := sink.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	// records содержит все JSON-объекты обоих потоков в общем получателе.
	records := decodeRecords(t, &output)
	// seen содержит набор значений id отдельно для каждого уровня.
	seen := map[string]map[float64]bool{"INFO": {}, "ERROR": {}}
	// record содержит очередную запись, проверяемую на уникальность в рамках уровня.
	for _, record := range records {
		// ids содержит набор уже записанных идентификаторов уровня текущей записи.
		ids := seen[record["level"].(string)]
		// id содержит идентификатор пары, записанный JSON как число.
		id := record["id"].(float64)
		if record["msg"] != "concurrent" || ids == nil || ids[id] || id < 0 || id >= count || id != float64(int(id)) {
			t.Fatalf("неверная или повторная запись журнала: %v", record)
		}
		ids[id] = true
	}
	if len(seen["INFO"]) != count || len(seen["ERROR"]) != count {
		t.Fatal("часть одновременных записей потеряна")
	}
}

// decodeRecords разбирает каждую выведенную строку как отдельный JSON-объект.
func decodeRecords(t *testing.T, output *bytes.Buffer) []map[string]any {
	t.Helper()
	// data содержит вывод без завершающего перевода строки для выделения отдельных записей.
	data := bytes.TrimSuffix(output.Bytes(), []byte{'\n'})
	// records накапливает разобранные записи без ограничения длины строки.
	var records []map[string]any
	if len(data) == 0 {
		return records
	}
	// line содержит очередную фактическую JSON-строку из выходного потока.
	for _, line := range bytes.Split(data, []byte{'\n'}) {
		// record содержит поля одного полного объекта JSON.
		var record map[string]any
		// err содержит отказ разбора целой строки.
		if err := json.Unmarshal(line, &record); err != nil {
			t.Fatal("выход содержит частичную JSON-запись", err)
		}
		records = append(records, record)
	}
	return records
}

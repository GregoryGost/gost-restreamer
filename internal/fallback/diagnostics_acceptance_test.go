package fallback

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/GregoryGost/gost-restreamer/internal/core"
	"github.com/GregoryGost/gost-restreamer/internal/monitoring/logging"
	"github.com/GregoryGost/gost-restreamer/internal/storage"
)

// preparationLogWriter направляет синхронный вывод действующего JSON-журнала в тестовый обработчик.
type preparationLogWriter func([]byte) (int, error)

// Write передаёт одну целую запись p обработчику и возвращает его результат журналу.
func (w preparationLogWriter) Write(p []byte) (int, error) { return w(p) }

// TestFallbackPublishesBeforePreparationDiagnosticWrite удерживает запись начала подготовки.
// Отдельный читатель должен уже видеть выбранное поколение и освобождённый слот подготовки.
func TestFallbackPublishesBeforePreparationDiagnosticWrite(t *testing.T) {
	// svc читает временную SQLite, asset содержит выбранную заглушку, для которой публикуется поколение.
	svc, _, asset, _ := acceptanceManagerService(t)
	// files содержит изолированное файловое хранилище подготовки.
	files, _ := acceptanceFileStore(t)
	// ctx ограничивает контрольные ожидания, cancel освобождает его срок.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	// writing передаёт задержанную запись, released разрешает завершить её вывод.
	writing, released := make(chan map[string]any, 1), make(chan struct{})
	// release освобождает барьер ровно один раз независимо от результата теста.
	release := sync.OnceFunc(func() {
		// Разрешает завершить вызов Write.
		close(released)
	})
	// sink использует настоящий INFO-обработчик журнала, err сообщает об отказах сценария.
	sink, err := logging.New(logging.Config{Level: slog.LevelInfo}, preparationLogWriter(func(p []byte) (int, error) {
		// Разбирает JSON-строку p и задерживает запись начала до независимого чтения SQLite.
		// record содержит одну запись. err сообщает об ошибке её декодирования.
		var record map[string]any
		if err := json.Unmarshal(p, &record); err != nil {
			return 0, err
		}
		if record["msg"] == "fallback_preparation" && record["result"] == "started" {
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
	t.Cleanup(func() {
		// Закрывает журнал после завершения менеджера и освобождения тестового получателя.
		// cleanup задаёт отдельный срок закрытия, stop освобождает таймер.
		cleanup, stop := context.WithTimeout(context.Background(), time.Second)
		defer stop()
		// err сообщает об ошибке вывода либо его незавершённом закрытии.
		if err := sink.Close(cleanup); err != nil {
			t.Error(err)
		}
	})
	// config задаёт прежние рабочие бюджеты и направляет диагностику в проверяемый журнал.
	config := acceptanceManagerConfig()
	config.Logger = sink.Logger()
	// run сохраняет синтетический вариант без запуска внешнего процесса.
	run := acceptanceRunFunc(func(_ context.Context, _ Command, _ *os.File, out io.Writer) (RunResult, error) {
		// Записывает управляемый вариант в файл out. err сообщает об ошибке записи.
		_, err := io.WriteString(out, "verified-variant")
		return RunResult{}, err
	})
	// m связывает настоящий менеджер подготовки с изолированными физическими портами.
	m := acceptanceNewManager(t, svc, files, config, &acceptanceInspection{}, run)
	t.Cleanup(func() {
		// Освобождает получателя до ожидания остановки менеджера при раннем выходе.
		release()
	})
	// reader доставляет настоящий синтетический PNG, job подтверждает переход владения загрузкой.
	reader := io.NopCloser(bytes.NewReader(acceptancePNG(t)))
	job, err := m.Upload(ctx, core.PreparationRequest{AssetID: asset.ID, ExpectedRevision: asset.Revision, Kind: core.AssetImage}, reader)
	if err != nil {
		_ = reader.Close()
		t.Fatal(err)
	}
	// id определяет проверяемое поколение по квитанции принятия.
	id := job.Generation().ID
	select {
	// record связывает пойманную запись с принятым поколением и исходной заглушкой.
	case record := <-writing:
		if record["level"] != "INFO" || record["asset_id"] != string(asset.ID) || record["generation_id"] != string(id) {
			t.Fatalf("неверная принадлежность записи начала подготовки: %v", record)
		}
	case <-ctx.Done():
		t.Fatal("журнал не получил начало подготовки")
	}
	// current и generation читаются отдельно от задания, пока физический вывод остановлен.
	current, err := svc.GetAsset(ctx, asset.ID)
	if err != nil || current.CurrentGenerationID != id || current.PendingGenerationID != "" {
		t.Fatalf("вывод начался раньше публикации комплекта: %+v %v", current, err)
	}
	generation, err := svc.GetGeneration(ctx, id)
	if err != nil || generation.State != core.PreparationPublished || generation.CleanupPending || generation.Attempt != 1 {
		t.Fatalf("публикация или освобождение попытки не завершены: %+v %v", generation, err)
	}
	release()
	// result подтверждает возврат фонового задания после освобождения вывода.
	result, err := job.Wait(ctx)
	if err != nil || result.Generation.ID != id || !result.Clean {
		t.Fatalf("после освобождения вывода потерян исход подготовки: %+v %v", result, err)
	}
}

// rejectedPreparationIssue внедряет отказ только при фиксации ISSUED на настоящей SQLite.
type rejectedPreparationIssue struct {
	// Store сохраняет транзакции, чтение и общую RuntimeAuthority настоящего хранилища.
	*storage.Store
	// failure задаёт точную причину отказа выдачи.
	failure error
}

// Write выполняет callback внутри настоящей транзакции ctx, заменяя только запись поколения.
func (s rejectedPreparationIssue) Write(ctx context.Context, callback func(core.Repositories) error) error {
	return s.Store.Write(ctx, func(r core.Repositories) error {
		// Оставляет остальные репозитории и сохранение остальных состояний без подмены.
		r.Artifacts = rejectedPreparationIssueRepository{ArtifactRepository: r.Artifacts, failure: s.failure}
		return callback(r)
	})
}

// rejectedPreparationIssueRepository подменяет только обновление поколения при выдаче.
type rejectedPreparationIssueRepository struct {
	// ArtifactRepository проводит настоящие чтения и записи артефактов текущей транзакции.
	core.ArtifactRepository
	// failure возвращается при попытке сохранить ISSUED.
	failure error
}

// UpdateGeneration сохраняет g с ожидаемой ревизией expected в пределах ctx, кроме перехода в ISSUED.
func (r rejectedPreparationIssueRepository) UpdateGeneration(ctx context.Context, g core.FallbackGeneration, expected uint64) error {
	if g.State == core.PreparationIssued {
		return r.failure
	}
	return r.ArtifactRepository.UpdateGeneration(ctx, g, expected)
}

// TestFallbackIssueFailureLogsClaimedAttempt проверяет номер захваченной попытки при отказе
// фиксации ISSUED, до запуска инструментов и публикации.
func TestFallbackIssueFailureLogsClaimedAttempt(t *testing.T) {
	// readSvc читает исходную SQLite, store предоставляет настоящие транзакции, asset выбирает заглушку.
	readSvc, store, asset, _ := acceptanceManagerService(t)
	// files предоставляет изолированную файловую область, которая не должна достичь генерации.
	files, _ := acceptanceFileStore(t)
	// failure отличает управляемый отказ выдачи от ошибок фикстуры или рабочего срока.
	failure := errors.New("контролируемый отказ записи выдачи подготовки")
	// svc подменяет только один переход поколения, err сообщает об отказах сценария.
	svc, err := core.NewService(rejectedPreparationIssue{Store: store, failure: failure}, store.Incarnation())
	if err != nil {
		t.Fatal(err)
	}
	// output накапливает ERROR до возврата фонового задания.
	var output bytes.Buffer
	// sink направляет терминальный отказ через настоящий обработчик JSON.
	sink, err := logging.New(logging.Config{Level: slog.LevelInfo}, io.Discard, &output)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		// Закрывает журнал после менеджера. ctx ограничивает ожидание, cancel освобождает срок.
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		// err сообщает об ошибке физического вывода или его незавершённом закрытии.
		if err := sink.Close(ctx); err != nil {
			t.Error(err)
		}
	})
	// config сохраняет тестовые рабочие бюджеты и направляет диагностику в sink.
	config := acceptanceManagerConfig()
	config.Logger = sink.Logger()
	// run сообщает об ошибочном достижении генерации после отказа выдачи.
	run := acceptanceRunFunc(func(context.Context, Command, *os.File, io.Writer) (RunResult, error) {
		// Возвращает самостоятельную причину при нарушении запрета запуска инструмента.
		t.Error("генератор запущен после отказа ISSUED")
		return RunResult{}, core.ErrInvalid
	})
	// m выполняет настоящую постановку в очередь, захват и компенсацию.
	m := acceptanceNewManager(t, svc, files, config, &acceptanceInspection{}, run)
	// ctx ограничивает контрольные чтения и ожидание задания, cancel освобождает срок.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	// reader содержит синтетический PNG, job подтверждает передачу владения загрузкой.
	reader := io.NopCloser(bytes.NewReader(acceptancePNG(t)))
	job, err := m.Upload(ctx, core.PreparationRequest{AssetID: asset.ID, ExpectedRevision: asset.Revision, Kind: core.AssetImage}, reader)
	if err != nil {
		_ = reader.Close()
		t.Fatal(err)
	}
	// result подтверждает исход раннего отказа и освобождение его ресурсов.
	result, err := job.Wait(ctx)
	if !errors.Is(err, failure) || !result.Clean {
		t.Fatalf("потерян ранний отказ выдачи или подтверждение очистки: %+v %v", result, err)
	}
	// persisted читает подтверждённую попытку через сервис без подмены записи.
	persisted, err := readSvc.GetGeneration(ctx, job.Generation().ID)
	if err != nil || persisted.Attempt != 1 || persisted.Issued || persisted.CleanupPending || persisted.State == core.PreparationPublished {
		t.Fatalf("ранний отказ не сохранил точную попытку и результат компенсации: %+v %v", persisted, err)
	}
	// record принимает единственный терминальный ERROR из реального журнала.
	var record map[string]any
	if err = json.Unmarshal(output.Bytes(), &record); err != nil {
		t.Fatal(err)
	}
	if record["msg"] != "fallback_preparation" || record["level"] != "ERROR" || record["result"] != "failed" ||
		record["stage"] != "issue" || record["attempt"] != float64(persisted.Attempt) || record["error"] != failure.Error() ||
		record["asset_id"] != string(asset.ID) || record["generation_id"] != string(persisted.ID) ||
		record["published"] != false || record["cleanup_confirmed"] != true {
		t.Fatalf("журнал потерял захваченную попытку или исход выдачи: %v", record)
	}
}

// TestFallbackDiagnosticsFollowPreparationResults проверяет связь начала и итога по Asset
// и поколению, отдельное подтверждение очистки и отказ резервирования до создания поколения.
func TestFallbackDiagnosticsFollowPreparationResults(t *testing.T) {
	// svc открывает настоящий Service. asset содержит выбранную заглушку, общую для попыток.
	svc, _, asset, _ := acceptanceManagerService(t)
	// files содержит изолированное файловое хранилище подготовки.
	files, _ := acceptanceFileStore(t)
	// output сохраняет записи штатных стадий и ошибок. Чтение начнётся после Wait всех заданий.
	var output bytes.Buffer
	// sink предоставляет действующий DEBUG-журнал, err сообщает об отказах сценария.
	sink, err := logging.New(logging.Config{Level: slog.LevelDebug}, &output, &output)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		// Закрывает журнал после остановки менеджера.
		// err сообщает об ошибке возврата синхронного вывода.
		if err := sink.Close(context.Background()); err != nil {
			t.Error(err)
		}
	})
	// c передаёт журнал менеджеру с тестовыми бюджетами вариантов.
	c := acceptanceManagerConfig()
	c.Logger = sink.Logger()
	// runnerStarted сигнализирует о физическом входе заглушки Runner в этап, который будет отменён.
	runnerStarted := make(chan struct{})
	// mode выбирает результат генератора и изменяется после Wait прежнего задания.
	mode := "published"
	// run пишет синтетический вариант для публикации или моделирует отмену выполняемого генератора.
	run := acceptanceRunFunc(func(ctx context.Context, _ Command, _ *os.File, out io.Writer) (RunResult, error) {
		// Имитирует генератор без выполнения внешней команды и ждёт отмену принятого задания.
		if mode == "canceled" {
			close(runnerStarted)
			<-ctx.Done()
			return RunResult{}, ctx.Err()
		}
		// err сообщает об ошибке записи синтетического готового варианта.
		_, err := io.WriteString(out, "verified-variant")
		return RunResult{}, err
	})
	// m связывает настоящие операции резервирования и очистки с тестовыми физическими портами.
	m := acceptanceNewManager(t, svc, files, c, &acceptanceInspection{}, run)
	// data содержит действительный PNG, необходимый для достижения генератора.
	data := acceptancePNG(t)
	// published сохраняет поколение, успешное по обоим независимым признакам результата.
	published := acceptanceUpload(t, m, svc, asset.ID, data)
	// ctx ограничивает ожидание отменяемого задания, cancel освобождает его срок.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	// current подтверждает опубликованное поколение для проверки результата отказов.
	current, err := svc.GetAsset(ctx, asset.ID)
	if err != nil || current.CurrentGenerationID != published.Generation.ID {
		t.Fatalf("публикация не сохранила новое поколение: %+v %v", current, err)
	}
	// rejected принадлежит вызывающему при неуспешном резервировании.
	rejected := io.NopCloser(bytes.NewReader(data))
	// job и rejectErr подтверждают отказ устаревшей ревизии без принятия тела и создания задания.
	job, rejectErr := m.Upload(ctx, core.PreparationRequest{AssetID: asset.ID, ExpectedRevision: asset.Revision, Kind: core.AssetImage}, rejected)
	if rejectErr == nil || job != nil {
		t.Fatalf("устаревшая ревизия принята: %v %v", job, rejectErr)
	}
	if err = rejected.Close(); err != nil {
		t.Fatal(err)
	}

	mode = "canceled"
	job, err = m.Upload(ctx, core.PreparationRequest{AssetID: asset.ID, ExpectedRevision: current.Revision, Kind: core.AssetImage}, io.NopCloser(bytes.NewReader(data)))
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-runnerStarted:
	case <-ctx.Done():
		t.Fatal("принятая подготовка не дошла до генератора")
	}
	job.Cancel()
	// canceled содержит итог фонового задания после отзыва и освобождения файлов.
	canceled, err := job.Wait(ctx)
	if !errors.Is(err, context.Canceled) || !canceled.Clean || canceled.Generation.ID == published.Generation.ID {
		t.Fatalf("отмена не подтвердила завершение своего поколения: %+v %v", canceled, err)
	}
	current, err = svc.GetAsset(ctx, asset.ID)
	if err != nil || current.CurrentGenerationID != published.Generation.ID || current.PendingGenerationID != "" {
		t.Fatalf("отмена замены нарушила рабочую заглушку: %+v %v", current, err)
	}

	// records хранит весь вывод подготовки с ключом результата для проверки единственности записей.
	records := make(map[string]map[string]any)
	// decoder разбирает фактический вывод, записанный до завершения каждого Wait.
	decoder := json.NewDecoder(&output)
	for {
		// record принимает одно событие из журнала.
		var record map[string]any
		// err различает конец вывода и ошибочный JSON.
		if err := decoder.Decode(&record); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			t.Fatal(err)
		}
		if record["msg"] != "fallback_preparation" {
			continue
		}
		// outcome называет стадию, generation отличает независимые задания одного Asset.
		outcome, _ := record["result"].(string)
		generation, _ := record["generation_id"].(string)
		// key связывает запись стадии с отдельной принятой попыткой либо отказом её резервирования.
		key := outcome + "/" + generation
		if records[key] != nil || record["asset_id"] != string(asset.ID) || record["operation"] != "upload" {
			t.Fatalf("неоднозначная принадлежность записи подготовки: %v", record)
		}
		records[key] = record
	}
	// success и stopped содержат терминальные записи поколений, независимо прочитанных из Job.
	success := records["published/"+string(published.Generation.ID)]
	stopped := records["canceled/"+string(canceled.Generation.ID)]
	// rejection содержит отказ до возникновения поколения.
	rejection := records["rejected/"]
	if len(records) != 5 || records["started/"+string(published.Generation.ID)]["level"] != "INFO" ||
		records["started/"+string(canceled.Generation.ID)]["level"] != "INFO" ||
		success["level"] != "INFO" || success["published"] != true || success["cleanup_confirmed"] != true ||
		stopped["level"] != "DEBUG" || stopped["published"] != false || stopped["cleanup_confirmed"] != true ||
		rejection["stage"] != "reserve" || rejection["error"] != rejectErr.Error() {
		t.Fatalf("журнал потерял цепочку подготовки, отмены либо отказа: %v", records)
	}
	// reason сохраняет полную синтетическую причину остановки генератора, а ok проверяет её тип.
	reason, ok := stopped["error"].(string)
	if !ok || !strings.Contains(reason, context.Canceled.Error()) {
		t.Fatalf("отмена записи потеряла причину: %v", stopped)
	}
}

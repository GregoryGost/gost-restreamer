package chat

import (
	"context"
	"errors"
	"log/slog"
	"strconv"
	"time"

	"github.com/GregoryGost/gost-restreamer/internal/chat/diagnostic"
	"github.com/GregoryGost/gost-restreamer/internal/core"
)

// sessionDiagnostic связывает события с неизменяемой эпохой session и аккаунтом accountID.
// Вызывающий при необходимости добавляет точный канал либо источник.
func sessionDiagnostic(ctx context.Context, session *managedSession, accountID core.ID, attr slog.Attr) context.Context {
	return diagnostic.With(ctx, slog.String("stream_id", string(session.streamID)),
		slog.String("session_id", string(session.fence.SessionID)), slog.String("account_id", string(accountID)), attr)
}

// attemptDiagnostic добавляет к ctx идентификатор одной попытки обнаружения или чтения.
// Исходный контекст сохраняет поля владельца для следующих попыток.
func (m *Manager) attemptDiagnostic(ctx context.Context) context.Context {
	if m.logger == nil {
		return ctx
	}
	return diagnostic.With(ctx, slog.String("attempt_id", strconv.FormatUint(m.diagnosticAttempt.Add(1), 10)))
}

// authorizationDiagnostic добавляет известный ID аккаунта и ID попытки к ctx проверки или записи.
// При создании аккаунта его ID станет известен только после подтверждения записи.
func authorizationDiagnostic(ctx context.Context, accountID, attemptID core.ID) context.Context {
	if accountID != "" {
		ctx = diagnostic.With(ctx, slog.String("account_id", string(accountID)))
	}
	return diagnostic.With(ctx, slog.String("attempt_id", string(attemptID)))
}

// chatFailure передаёт типизированную причину ошибки err и уровень записи. fallback описывает
// отказ текущей стадии, когда доменная ошибка не даёт более точного объяснения.
func chatFailure(err error, fallback string) (slog.Level, string, string) {
	switch {
	case err == nil:
		return slog.LevelInfo, "succeeded", ""
	case errors.Is(err, ErrCredentialCommitUnknown):
		return slog.LevelWarn, "unknown", "commit_unknown"
	case errors.Is(err, context.Canceled), errors.Is(err, core.ErrClosed):
		return slog.LevelInfo, "canceled", "canceled"
	case errors.Is(err, context.DeadlineExceeded):
		return slog.LevelWarn, "failed", "timeout"
	case errors.Is(err, core.ErrStale):
		return slog.LevelWarn, "failed", "stale"
	case errors.Is(err, core.ErrConflict):
		return slog.LevelWarn, "failed", "conflict"
	case errors.Is(err, core.ErrBusy):
		return slog.LevelWarn, "failed", string(core.ChatReasonLimit)
	default:
		return slog.LevelWarn, "failed", fallback
	}
}

// logCredentialsCheck записывает результат проверки до попытки сохранить полномочия.
// provider задаёт площадку, reason и err содержат исход проверки, ctx связывает её с записью.
func (m *Manager) logCredentialsCheck(ctx context.Context, provider core.ChatProvider, reason core.ChatReason, err error) {
	if err != nil && reason == core.ChatReasonNone {
		reason = core.ChatReasonNetwork
	}
	// level, result и detail отделяют ошибку проверки от отмены или подтверждения.
	level, result, detail := chatFailure(err, string(reason))
	diagnostic.Event(ctx, m.logger, level, "chat_credentials_check", provider, "authorize", slog.String("result", result), slog.String("reason", detail))
}

// credentialRefreshDiagnostic хранит исходы одного обращения к владельцу полномочий до снятия
// допуска аккаунта. Сетевой обмен, CAS и сверка ранее неизвестной записи имеют отдельные исходы.
type credentialRefreshDiagnostic struct {
	// provider задаёт площадку прочитанного аккаунта.
	provider core.ChatProvider
	// checked отмечает вызов проверки, а exchanged сообщает о получении нового набора
	// или возможном использовании одноразового токена.
	checked   bool
	exchanged bool
	// checkErr содержит отказ проверки или обмена до CAS.
	checkErr error
	// writeID идентифицирует начатый CAS, writeErr сообщает его исход после сверки квитанции.
	writeID  core.ID
	writeErr error
	// reconciled идентифицирует подтверждённую поздним чтением прежнюю запись.
	reconciled core.ID
}

// log записывает наблюдения о проверке, обмене и записи после освобождения допуска аккаунта.
// ctx содержит корреляцию вызывающего, accountID связывает каждый этап с прочитанным аккаунтом.
func (d credentialRefreshDiagnostic) log(ctx context.Context, logger *slog.Logger, accountID core.ID) {
	if logger == nil || d.provider == "" {
		return
	}
	ctx = diagnostic.With(ctx, slog.String("account_id", string(accountID)))
	if d.reconciled != "" {
		diagnostic.Event(ctx, logger, slog.LevelInfo, "chat_credentials_commit", d.provider, "reconcile_credentials",
			slog.String("result", "reconciled"), slog.String("credential_write_id", string(d.reconciled)))
	}
	if d.checked {
		// fallback отражает безопасную доменную причину, включая временный отказ сети или квоты.
		_, fallback := credentialStatus(d.checkErr)
		// level, result и reason описывают сетевой этап. event уточняет, был ли получен новый набор.
		level, result, reason := chatFailure(d.checkErr, string(fallback))
		event := "chat_credentials_check"
		if d.exchanged || d.provider == core.ChatVKVideoLive {
			event = "chat_credentials_refresh"
		} else if d.checkErr == nil {
			level = slog.LevelDebug
		}
		diagnostic.Event(ctx, logger, level, event, d.provider, "refresh_credentials",
			slog.String("result", result), slog.String("reason", reason), slog.String("credential_write_id", string(d.writeID)))
	}
	if d.writeID != "" {
		// level, result и reason описывают подтверждённую запись или остающийся неопределённым исход.
		level, result, reason := chatFailure(d.writeErr, string(core.ChatReasonConfiguration))
		diagnostic.Event(ctx, logger, level, "chat_credentials_commit", d.provider, "refresh_credentials",
			slog.String("result", result), slog.String("reason", reason), slog.String("credential_write_id", string(d.writeID)))
	}
}

// logChatRetry записывает рассчитанную задержку delay и нижнюю границу floor.
// Для обнаружения floor может включать локальный темп и квоту. Для чтения
// и опроса кода это указание площадки. kind называет механизм расчёта задержки,
// operation и reason объясняют причину нового вызова.
func logChatRetry(ctx context.Context, logger *slog.Logger, provider core.ChatProvider, operation, kind, reason string, delay, floor time.Duration) {
	// level скрывает штатные опросы эфира и кода устройства при уровне INFO.
	level := slog.LevelInfo
	if kind == "device_poll" && reason == "authorization_pending" && floor <= 0 ||
		operation == "discover" && (reason == string(core.ChatReasonNoBroadcast) || reason == "resolve_broadcast") {
		level = slog.LevelDebug
	}
	// floorField отделяет смешанный минимум обнаружения от рекомендации площадки для прочих операций.
	floorField := "retry_after_ms"
	if operation == "discover" {
		floorField = "retry_floor_ms"
	}
	diagnostic.Event(ctx, logger, level, "chat_retry_scheduled", provider, operation,
		slog.String("retry_kind", kind), slog.String("reason", reason), slog.Int64("retry_delay_ms", max(0, delay).Milliseconds()),
		slog.Int64(floorField, max(0, floor).Milliseconds()))
}

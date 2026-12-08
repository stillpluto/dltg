package tgclient

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/gotd/td/telegram/auth"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
	"github.com/pluto/dltg/internal/service"
)

var fatalAuthErrorTypes = []string{
	"AUTH_KEY_UNREGISTERED",
	"AUTH_KEY_DUPLICATED",
	"AUTH_KEY_INVALID",
	"SESSION_REVOKED",
	"SESSION_EXPIRED",
	"USER_DEACTIVATED",
	"USER_DEACTIVATED_BAN",
}

// ClassifyTGError 将 Telegram RPC 或传输层错误映射为领域错误，并标记是否需要人工重新登录。
func ClassifyTGError(err error) (*service.DomainError, bool) {
	if err == nil {
		return nil, false
	}

	var existing *service.DomainError
	if errors.As(err, &existing) {
		return existing, existing.Code == service.ErrAuthRequired
	}

	if d, ok := tgerr.AsFloodWait(err); ok {
		sec := int(d.Seconds())
		if sec < 1 {
			sec = 1
		}
		return service.NewRateLimitedError(fmt.Sprintf("telegram flood wait: %ds", sec), sec), false
	}

	if auth.IsKeyUnregistered(err) || tgerr.Is(err, fatalAuthErrorTypes...) {
		return service.NewAuthRequiredError("telegram session expired or revoked; run `dltg login`", err), true
	}

	if rpcErr, ok := tgerr.As(err); ok {
		if rpcErr.Code == 401 {
			return service.NewAuthRequiredError("telegram unauthorized; run `dltg login`", err), true
		}
		if rpcErr.Code >= 400 && rpcErr.Code < 500 {
			return service.NewInvalidRequestError(fmt.Sprintf("telegram rejected request: %s", rpcErr.Message)), false
		}
	}

	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return service.NewUnavailableError("telegram request timed out or canceled", err), false
	}

	return service.NewUnavailableError(fmt.Sprintf("telegram unavailable: %v", err), err), false
}

// ExtractSentMessageInfo 从 Telegram UpdatesClass 中提取真实 message_id 与发送时间戳。
func ExtractSentMessageInfo(u tg.UpdatesClass, fallbackNow time.Time) (int, int64) {
	fallbackDate := fallbackNow.Unix()
	switch v := u.(type) {
	case *tg.UpdateShortSentMessage:
		date := int64(v.Date)
		if date == 0 {
			date = fallbackDate
		}
		return v.ID, date
	case *tg.UpdateShortMessage:
		date := int64(v.Date)
		if date == 0 {
			date = fallbackDate
		}
		return v.ID, date
	case *tg.Updates:
		return extractFromUpdateList(v.Updates, v.Date, fallbackDate)
	case *tg.UpdatesCombined:
		return extractFromUpdateList(v.Updates, v.Date, fallbackDate)
	case *tg.UpdateShort:
		return extractFromUpdateList([]tg.UpdateClass{v.Update}, v.Date, fallbackDate)
	default:
		return 0, fallbackDate
	}
}

func extractFromUpdateList(updates []tg.UpdateClass, topDate int, fallbackDate int64) (int, int64) {
	date := int64(topDate)
	if date == 0 {
		date = fallbackDate
	}
	var fallbackID int
	for _, upd := range updates {
		switch u := upd.(type) {
		case *tg.UpdateNewMessage:
			if msg, ok := u.Message.(*tg.Message); ok {
				d := int64(msg.Date)
				if d == 0 {
					d = date
				}
				return msg.ID, d
			}
		case *tg.UpdateMessageID:
			fallbackID = u.ID
		}
	}
	return fallbackID, date
}

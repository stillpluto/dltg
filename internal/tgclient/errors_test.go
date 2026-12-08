package tgclient

import (
	"errors"
	"testing"
	"time"

	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
	"github.com/pluto/dltg/internal/service"
)

func TestClassifyTGError(t *testing.T) {
	de, fatal := ClassifyTGError(tgerr.New(420, "FLOOD_WAIT_25"))
	if fatal || de.Code != service.ErrRateLimited || de.HTTPStatus != 429 || de.RetryAfterSeconds != 25 {
		t.Fatalf("unexpected flood wait classification: de=%+v fatal=%v", de, fatal)
	}

	de, fatal = ClassifyTGError(tgerr.New(401, "AUTH_KEY_UNREGISTERED"))
	if !fatal || de.Code != service.ErrAuthRequired || de.HTTPStatus != 503 {
		t.Fatalf("expected fatal auth error, got de=%+v fatal=%v", de, fatal)
	}

	de, fatal = ClassifyTGError(tgerr.New(400, "MESSAGE_TOO_LONG"))
	if fatal || de.Code != service.ErrInvalidRequest || de.HTTPStatus != 400 {
		t.Fatalf("expected invalid request error, got de=%+v fatal=%v", de, fatal)
	}

	de, fatal = ClassifyTGError(errors.New("dial tcp timeout"))
	if fatal || de.Code != service.ErrTGUnavailable || de.HTTPStatus != 503 {
		t.Fatalf("expected unavailable error, got de=%+v fatal=%v", de, fatal)
	}
}

func TestExtractSentMessageInfo(t *testing.T) {
	now := time.Unix(1700000123, 0)

	id, dt := ExtractSentMessageInfo(&tg.UpdateShortSentMessage{ID: 42, Date: 1700000999}, now)
	if id != 42 || dt != 1700000999 {
		t.Fatalf("UpdateShortSentMessage got id=%d dt=%d", id, dt)
	}

	id, dt = ExtractSentMessageInfo(&tg.Updates{
		Date: 1700000500,
		Updates: []tg.UpdateClass{
			&tg.UpdateMessageID{ID: 88, RandomID: 123},
			&tg.UpdateNewMessage{Message: &tg.Message{ID: 88, Date: 1700000555}},
		},
	}, now)
	if id != 88 || dt != 1700000555 {
		t.Fatalf("Updates got id=%d dt=%d", id, dt)
	}

	id, dt = ExtractSentMessageInfo(&tg.UpdatesCombined{
		Date: 1700000600,
		Updates: []tg.UpdateClass{
			&tg.UpdateMessageID{ID: 99, RandomID: 456},
		},
	}, now)
	if id != 99 || dt != 1700000600 {
		t.Fatalf("UpdatesCombined fallback got id=%d dt=%d", id, dt)
	}
}

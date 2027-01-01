package types

import (
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestTwitchMessageStruct(t *testing.T) {
	t.Run("TwitchMessage has required fields", func(t *testing.T) {
		msg := TwitchMessage{
			Username:   "testuser",
			Text:       "Hello Pedro!",
			IsCommand:  false,
			StopReason: "stop",
			Time:       time.Now(),
			UUID:       uuid.New(),
		}

		if msg.Username != "testuser" {
			t.Errorf("expected testuser, got %s", msg.Username)
		}
		if msg.Text != "Hello Pedro!" {
			t.Errorf("expected Hello Pedro!, got %s", msg.Text)
		}
	})

	t.Run("TwitchMessage can have nil UUID", func(t *testing.T) {
		msg := TwitchMessage{
			Username: "testuser",
			Text:     "Hello",
		}
		_ = msg.UUID
	})
}

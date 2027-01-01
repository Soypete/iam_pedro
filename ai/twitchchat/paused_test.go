//go:build !windows

package twitchchat

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Soypete/twitch-llm-bot/ai"
	"github.com/Soypete/twitch-llm-bot/logging"
	"github.com/Soypete/twitch-llm-bot/metrics"
	"github.com/Soypete/twitch-llm-bot/types"
	"github.com/google/uuid"
)

// TestSingleMessageResponse_paused starts on an active profile that Kei then
// unassigns: the client reports ai.ErrChatPaused and counts no failure.
func TestSingleMessageResponse_paused(t *testing.T) {
	dir, err := os.MkdirTemp("", "kei-") // t.TempDir() is too long for a socket path on macOS
	if err != nil {
		t.Fatalf("mkdir temp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	socket := filepath.Join(dir, "rt.sock")
	ln, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	var unassigned atomic.Bool
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		profile := `,"model_profile":{"profile_id":"mp-1","status":"active","model":"m","endpoint":"http://127.0.0.1:1"}`
		if unassigned.Load() {
			profile = ""
		}
		_, _ = io.WriteString(w, `{"schema":"kei.agent-config/v1","connectors":[]`+profile+`}`)
	})}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	t.Setenv("KEI_RUNTIME_SOCKET_PATH", socket)
	t.Setenv("KEI_RUNTIME_TOKEN", "test-token")

	client, err := Setup(logging.Default())
	if err != nil {
		t.Fatalf("Setup() error = %v", err)
	}
	unassigned.Store(true)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); client.WatchModel(ctx, 5*time.Millisecond) }()
	t.Cleanup(func() { cancel(); <-done; metrics.ChatPausedNoActiveProfile.Set(0) })
	for deadline := time.Now().Add(5 * time.Second); metrics.ChatPausedNoActiveProfile.Value() != 1; {
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for chat to pause")
		}
		time.Sleep(2 * time.Millisecond)
	}

	failed, apologies := metrics.FailedLLMGenCount.Value(), metrics.TwitchChatTurnApologyCount.Value()
	got, err := client.SingleMessageResponse(ctx, types.TwitchMessage{Username: "viewer", Text: "hi"}, uuid.New())
	if !errors.Is(err, ai.ErrChatPaused) || got.Text != "" {
		t.Fatalf("SingleMessageResponse() = %q, %v, want no text and ai.ErrChatPaused", got.Text, err)
	}
	if want := "chat is paused: no active kei model profile"; err.Error() != want {
		t.Errorf("error = %q, want %q", err, want)
	}
	if metrics.FailedLLMGenCount.Value() != failed || metrics.TwitchChatTurnApologyCount.Value() != apologies {
		t.Error("a paused turn was counted as a failure or an apology")
	}
}

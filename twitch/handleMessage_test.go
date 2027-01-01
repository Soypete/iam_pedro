package twitchirc

import (
	"bytes"
	"context"
	"fmt"
	"reflect"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Soypete/twitch-llm-bot/ai"
	"github.com/Soypete/twitch-llm-bot/logging"
	"github.com/Soypete/twitch-llm-bot/metrics"
	types "github.com/Soypete/twitch-llm-bot/types"
	v2 "github.com/gempir/go-twitch-irc/v2"
	"github.com/google/uuid"
)

func Test_cleanMessage(t *testing.T) {
	tests := []struct {
		name string
		msg  v2.PrivateMessage
		want types.TwitchMessage
	}{
		{
			name: "Restream+Youtube",
			msg: v2.PrivateMessage{
				User: v2.User{
					DisplayName: "[RestreamBot]",
				},
				Message: "[YouTube: IMJONEZZ] Yeah, conversation history, is that what you're wondering about?",
			},
			want: types.TwitchMessage{
				Username: "IMJONEZZ",
				Text:     "Yeah, conversation history, is that what you're wondering about?",
			},
		},
		{
			name: "Restream+Youtube",
			msg: v2.PrivateMessage{
				User: v2.User{
					DisplayName: "[RestreamBot]",
				},
				Message: "[YouTube: MD Habib] Also i have to make a chatbot",
			},
			want: types.TwitchMessage{
				Username: "MD Habib",
				Text:     "Also i have to make a chatbot",
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := cleanMessage(tt.msg); !reflect.DeepEqual(got.Username, tt.want.Username) && !reflect.DeepEqual(got.Text, tt.want.Text) {
				t.Errorf("cleanMessage() = %v, want %v", got, tt.want)
			}
		})
	}
}

func Test_needsResponseChat(t *testing.T) {
	tests := []struct {
		name string
		msg  types.TwitchMessage
		want bool
	}{
		{
			name: "Pedro",
			msg: types.TwitchMessage{
				Text: "hey, Pedro tell me a joke",
			},
			want: true,
		},
		{
			name: "llm",
			msg: types.TwitchMessage{
				Text: "hey, llm tell me a joke",
			},
			want: true,
		},
		{
			name: "bot",
			msg: types.TwitchMessage{
				Text: "hey, bot tell me a joke",
			},
			want: true,
		},
		{
			name: "no response",
			msg: types.TwitchMessage{
				Text: "hey, tell me a joke",
			},
			want: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := needsResponseChat(tt.msg); got != tt.want {
				t.Errorf("needsResponseChat() = %v, want %v", got, tt.want)
			}
		})
	}
}

type fakeChatter struct {
	calls int64
}

func (f *fakeChatter) SingleMessageResponse(ctx context.Context, msg types.TwitchMessage, messageID uuid.UUID) (types.TwitchMessage, error) {
	atomic.AddInt64(&f.calls, 1)
	return types.TwitchMessage{
		Username: "Pedro",
		Text:     "hi",
	}, nil
}

type fakeChatResponseWriter struct {
	insertMessageCalls  int64
	insertResponseCalls int64
	mu                  sync.Mutex // guards responseModels
	responseModels      []string
}

func (f *fakeChatResponseWriter) InsertMessage(ctx context.Context, msg types.TwitchMessage) (uuid.UUID, error) {
	atomic.AddInt64(&f.insertMessageCalls, 1)
	return uuid.New(), nil
}

func (f *fakeChatResponseWriter) InsertResponse(ctx context.Context, resp types.TwitchMessage, modelName string) error {
	atomic.AddInt64(&f.insertResponseCalls, 1)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.responseModels = append(f.responseModels, modelName)
	return nil
}

func TestHandleChat_RepliesOnlyWhenMentioned(t *testing.T) {
	tests := []struct {
		name           string
		displayName    string
		message        string
		wantLLMCalls   int
		wantInsertMsg  int
		wantInsertResp int
	}{
		{
			name:           "capitalized mention",
			displayName:    "viewer",
			message:        "hey Pedro, what is Go?",
			wantLLMCalls:   1,
			wantInsertMsg:  1,
			wantInsertResp: 1,
		},
		{
			name:           "lowercase mention",
			displayName:    "viewer",
			message:        "hey pedro",
			wantLLMCalls:   1,
			wantInsertMsg:  1,
			wantInsertResp: 1,
		},
		{
			name:        "no mention",
			displayName: "viewer",
			message:     "nice stream today",
		},
		{
			name:        "nightbot ignored",
			displayName: "Nightbot",
			message:     "Pedro is here",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fakeDB := &fakeChatResponseWriter{}
			fakeLLM := &fakeChatter{}
			irc := &IRC{
				db:              fakeDB,
				llm:             fakeLLM,
				modelName:       func() string { return "test" },
				logger:          logging.Default(),
				asyncResponseCh: make(chan types.TwitchMessage, 1),
				chatTurnCh:      make(chan types.TwitchMessage, chatTurnQueueSize),
				client:          v2.NewClient("test", "oauth:test"),
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if tt.wantLLMCalls > 0 {
				go irc.handleChatTurns(ctx)
			}

			irc.HandleChat(ctx, v2.PrivateMessage{
				User:    v2.User{DisplayName: tt.displayName},
				Message: tt.message,
			})

			if tt.wantLLMCalls == 0 {
				// No mention (or Nightbot): nothing may have been
				// enqueued. No worker is running, so this is exact.
				if got := len(irc.chatTurnCh); got != 0 {
					t.Errorf("chatTurnCh len = %d, want 0 (no turn enqueued)", got)
				}
			}

			waitForTurn(t, 2*time.Second, func() bool {
				return atomic.LoadInt64(&fakeLLM.calls) == int64(tt.wantLLMCalls) &&
					atomic.LoadInt64(&fakeDB.insertMessageCalls) == int64(tt.wantInsertMsg) &&
					atomic.LoadInt64(&fakeDB.insertResponseCalls) == int64(tt.wantInsertResp)
			})
		})
	}
}

// waitFor polls cond until it is true or the timeout elapses.
func waitForTurn(t *testing.T, timeout time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("condition not met within %v", timeout)
}

type slowChatter struct {
	release chan struct{}
	done    chan struct{}
}

func (s *slowChatter) SingleMessageResponse(ctx context.Context, msg types.TwitchMessage, messageID uuid.UUID) (types.TwitchMessage, error) {
	<-s.release
	close(s.done)
	return types.TwitchMessage{Username: "Pedro", Text: "hi"}, nil
}

func TestHandleChat_returnsBeforeTurnFinishes(t *testing.T) {
	release := make(chan struct{})
	slow := &slowChatter{release: release, done: make(chan struct{})}
	irc := &IRC{
		db:         &fakeChatResponseWriter{},
		llm:        slow,
		modelName:  func() string { return "test" },
		logger:     logging.Default(),
		chatTurnCh: make(chan types.TwitchMessage, chatTurnQueueSize),
		client:     v2.NewClient("test", "oauth:test"),
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go irc.handleChatTurns(ctx)

	// HandleChat must enqueue and return while the slow turn is still
	// running in the worker.
	irc.HandleChat(ctx, v2.PrivateMessage{
		User:    v2.User{DisplayName: "viewer"},
		Message: "hey pedro",
	})
	select {
	case <-slow.done:
		t.Fatal("the turn finished before HandleChat was even called back; the turn is not off the callback")
	default:
	}

	close(release)
	waitForTurn(t, 2*time.Second, func() bool {
		select {
		case <-slow.done:
			return true
		default:
			return false
		}
	})
}

func TestHandleChat_dropsWhenQueueFull(t *testing.T) {
	before := metrics.TwitchChatTurnDroppedCount.Value()
	irc := &IRC{
		db:         &fakeChatResponseWriter{},
		llm:        &fakeChatter{},
		modelName:  func() string { return "test" },
		logger:     logging.Default(),
		chatTurnCh: make(chan types.TwitchMessage, chatTurnQueueSize),
		client:     v2.NewClient("test", "oauth:test"),
	}
	// Fill the queue with no worker draining it.
	for i := 0; i < cap(irc.chatTurnCh); i++ {
		irc.chatTurnCh <- types.TwitchMessage{Username: "viewer", Text: "pedro"}
	}

	// The next mention must be dropped, not block the callback.
	done := make(chan struct{})
	go func() {
		irc.HandleChat(context.Background(), v2.PrivateMessage{
			User:    v2.User{DisplayName: "viewer"},
			Message: "pedro",
		})
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("HandleChat blocked on a full queue")
	}
	if got := metrics.TwitchChatTurnDroppedCount.Value(); got != before+1 {
		t.Errorf("TwitchChatTurnDroppedCount = %d, want %d", got, before+1)
	}
}

func TestHandleChatTurns_stopsOnCancelWithoutRunningQueuedTurn(t *testing.T) {
	fakeDB := &fakeChatResponseWriter{}
	fakeLLM := &fakeChatter{}
	irc := &IRC{
		db:         fakeDB,
		llm:        fakeLLM,
		modelName:  func() string { return "test" },
		logger:     logging.Default(),
		chatTurnCh: make(chan types.TwitchMessage, chatTurnQueueSize),
		client:     v2.NewClient("test", "oauth:test"),
	}
	ctx, cancel := context.WithCancel(context.Background())
	// Enqueue and cancel BEFORE the worker starts, so the worker is
	// deterministic: both select cases are ready, and whichever side it
	// takes, the turn must not run.
	irc.chatTurnCh <- types.TwitchMessage{Username: "viewer", Text: "pedro"}
	cancel()
	done := make(chan struct{})
	go func() {
		irc.handleChatTurns(ctx)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("chat turn worker did not stop after ctx cancel")
	}
	if got := atomic.LoadInt64(&fakeLLM.calls); got != 0 {
		t.Errorf("LLM calls = %d, want 0 (no turn runs after shutdown)", got)
	}
	if got := atomic.LoadInt64(&fakeDB.insertMessageCalls); got != 0 {
		t.Errorf("insertMessage calls = %d, want 0", got)
	}
}

// gatedChatter blocks the first turn until release and records how many
// turns ever ran concurrently. A second concurrent turn (which would mean a
// second worker) is not gated and completes immediately.
type gatedChatter struct {
	release       chan struct{}
	firstStarted  chan struct{}
	firstGated    int32
	calls         int64
	concurrent    int64
	maxConcurrent int64
}

func (g *gatedChatter) SingleMessageResponse(ctx context.Context, msg types.TwitchMessage, messageID uuid.UUID) (types.TwitchMessage, error) {
	atomic.AddInt64(&g.calls, 1)
	cur := atomic.AddInt64(&g.concurrent, 1)
	for {
		max := atomic.LoadInt64(&g.maxConcurrent)
		if cur <= max || atomic.CompareAndSwapInt64(&g.maxConcurrent, max, cur) {
			break
		}
	}
	gated := false
	if cur == 1 && atomic.CompareAndSwapInt32(&g.firstGated, 0, 1) {
		gated = true
		close(g.firstStarted)
	}
	if gated {
		<-g.release
	}
	atomic.AddInt64(&g.concurrent, -1)
	return types.TwitchMessage{Username: "Pedro", Text: "hi"}, nil
}

func TestStartChatTurnWorker_startsOnceAndRunsTurnsOneAtATime(t *testing.T) {
	gated := &gatedChatter{release: make(chan struct{}), firstStarted: make(chan struct{})}
	irc := &IRC{
		db:         &fakeChatResponseWriter{},
		llm:        gated,
		modelName:  func() string { return "test" },
		logger:     logging.Default(),
		chatTurnCh: make(chan types.TwitchMessage, chatTurnQueueSize),
		client:     v2.NewClient("test", "oauth:test"),
		wg:         &sync.WaitGroup{},
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Two starts, as on a reconnect, must give exactly one worker.
	irc.startChatTurnWorker(ctx)
	irc.startChatTurnWorker(ctx)

	irc.HandleChat(ctx, v2.PrivateMessage{User: v2.User{DisplayName: "viewer"}, Message: "hey pedro"})
	irc.HandleChat(ctx, v2.PrivateMessage{User: v2.User{DisplayName: "viewer"}, Message: "pedro again"})

	<-gated.firstStarted
	// While the first turn is gated, a second worker would have already run
	// the second turn. Give it time to appear, then assert it did not.
	time.Sleep(100 * time.Millisecond)
	if got := atomic.LoadInt64(&gated.maxConcurrent); got != 1 {
		t.Fatalf("maxConcurrent = %d, want 1 (two workers are running turns at once)", got)
	}

	close(gated.release)
	waitForTurn(t, 2*time.Second, func() bool {
		return atomic.LoadInt64(&gated.calls) == 2
	})
	if got := atomic.LoadInt64(&gated.maxConcurrent); got != 1 {
		t.Errorf("maxConcurrent = %d, want 1", got)
	}
}

func TestRunChatTurn_storesCurrentModel(t *testing.T) {
	model := "model-1"
	db := &fakeChatResponseWriter{}
	irc := &IRC{
		db:              db,
		llm:             &fakeChatter{},
		modelName:       func() string { return model },
		moderationModel: "moderation-model",
		logger:          logging.Default(),
	}
	irc.runChatTurn(context.Background(), types.TwitchMessage{Username: "viewer", Text: "hi pedro"})
	model = "model-2"
	irc.runChatTurn(context.Background(), types.TwitchMessage{Username: "viewer", Text: "hi pedro"})

	if want := []string{"model-1", "model-2"}; !slices.Equal(db.responseModels, want) {
		t.Errorf("stored models = %v, want %v", db.responseModels, want)
	}
}

func TestSetupTwitchIRC_requiresModelName(t *testing.T) {
	setups := map[string]func() (*IRC, error){
		"plain": func() (*IRC, error) {
			return SetupTwitchIRC(&sync.WaitGroup{}, &fakeChatter{}, nil, &fakeChatResponseWriter{}, nil)
		},
		"with moderation": func() (*IRC, error) {
			return SetupTwitchIRCWithModeration(&sync.WaitGroup{}, &fakeChatter{}, nil, &fakeChatResponseWriter{}, nil, nil, "moderation-model", nil)
		},
	}
	for name, setup := range setups {
		t.Run(name, func(t *testing.T) {
			if irc, err := setup(); err == nil || irc != nil {
				t.Fatalf("setup = %v, %v, want nil and an error", irc, err)
			}
		})
	}
}

type pausedChatter struct{}

func (pausedChatter) SingleMessageResponse(context.Context, types.TwitchMessage, uuid.UUID) (types.TwitchMessage, error) {
	return types.TwitchMessage{}, fmt.Errorf("no profile: %w", ai.ErrChatPaused)
}

func TestRunChatTurn_pausedSendsAndLogsNothing(t *testing.T) {
	db := &fakeChatResponseWriter{}
	var logs bytes.Buffer
	irc := &IRC{
		db:        db,
		llm:       pausedChatter{},
		modelName: func() string { return "test" },
		logger:    logging.NewLogger(logging.LogLevel("info"), &logs),
	}
	irc.runChatTurn(context.Background(), types.TwitchMessage{Username: "viewer", Text: "hi pedro"})
	if got := atomic.LoadInt64(&db.insertResponseCalls); got != 0 {
		t.Errorf("responses stored = %d, want 0", got)
	}
	if logs.Len() != 0 {
		t.Errorf("logs = %q, want none at info and above", logs.String())
	}
}

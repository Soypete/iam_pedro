//go:build !windows

package pedro

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Soypete/twitch-llm-bot/metrics"
	"github.com/haikeilabs/agentware/go/kei/runtimesocket"
)

// fakeProxy is a kei-proxy socket that answers GET /v1/agent-config with its
// current status and body.
type fakeProxy struct {
	path   string
	mu     sync.Mutex
	status int
	body   string
	reads  int
	// failFirst is how many reads answer 503 first; set it before use.
	failFirst int
}

func (p *fakeProxy) set(status int, body string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.status, p.body = status, body
}

func (p *fakeProxy) readCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.reads
}

func (p *fakeProxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet || r.URL.Path != "/v1/agent-config" {
		http.NotFound(w, r)
		return
	}
	p.mu.Lock()
	p.reads++
	status, body := p.status, p.body
	if p.reads <= p.failFirst {
		status, body = http.StatusServiceUnavailable, `{}`
	}
	p.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = io.WriteString(w, body)
}

func startFakeProxy(t *testing.T, body string) *fakeProxy {
	t.Helper()
	t.Setenv("KEI_RUNTIME_TOKEN", "test-runtime-token")
	// macOS caps socket paths near 104 bytes; t.TempDir() is too long.
	dir, err := os.MkdirTemp("", "kei-")
	if err != nil {
		t.Fatalf("mkdir temp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	p := &fakeProxy{path: filepath.Join(dir, "rt.sock"), status: http.StatusOK, body: body}
	ln, err := net.Listen("unix", p.path)
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	srv := &http.Server{Handler: p}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	return p
}

// agentConfigBody is a kei.agent-config/v1 answer; profile nil means no
// assignment.
func agentConfigBody(t *testing.T, profile map[string]any) string {
	t.Helper()
	body := map[string]any{"schema": runtimesocket.AgentConfigSchema, "connectors": []any{}}
	if profile != nil {
		body["model_profile"] = profile
	}
	data, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return string(data)
}

func activeProfile(model, endpoint string) map[string]any {
	return map[string]any{"profile_id": "mp-1", "status": "active", "model": model, "endpoint": endpoint}
}

// fakeLLM is an OpenAI-compatible server that replies with its own name and
// the requested model. When gate is set, it reports each request on entered
// and answers after gate is closed.
type fakeLLM struct {
	*httptest.Server
	entered chan struct{}
	calls   atomic.Int64
}

func startFakeLLM(t *testing.T, name string, gate chan struct{}) *fakeLLM {
	t.Helper()
	f := &fakeLLM{entered: make(chan struct{}, 8)}
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Model string `json:"model"`
		}
		f.calls.Add(1)
		_ = json.NewDecoder(r.Body).Decode(&req)
		if gate != nil {
			f.entered <- struct{}{}
			<-gate
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{
			"message":       map[string]any{"role": "assistant", "content": name + "/" + req.Model},
			"finish_reason": "stop",
		}}})
	}))
	t.Cleanup(f.Close)
	return f
}

func newModelAgent(t *testing.T, socketPath string, logs io.Writer) *Agent {
	t.Helper()
	agent, err := New(Config{
		SocketPath: socketPath,
		KeiClient:  allowClient(),
		Logger:     slog.New(slog.NewTextHandler(logs, nil)),
	})
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	return agent
}

func chat(t *testing.T, agent *Agent) string {
	t.Helper()
	got, err := agent.Chat(context.Background(), ChatRequest{SystemPrompt: "you are pedro", UserMessage: "viewer: hi"})
	if err != nil {
		t.Fatalf("Chat() error = %v", err)
	}
	return got
}

func watchModel(t *testing.T, agent *Agent, interval time.Duration) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); agent.WatchModel(ctx, interval) }()
	t.Cleanup(func() { cancel(); <-done })
}

// startWatch runs WatchModel with a short interval. The returned func waits
// until n more reads have started, so the n-1 before them are handled.
func startWatch(t *testing.T, agent *Agent, proxy *fakeProxy) func(n int) {
	t.Helper()
	watchModel(t, agent, 5*time.Millisecond)
	return func(n int) {
		t.Helper()
		start := proxy.readCount()
		eventually(t, "profile re-reads", func() bool { return proxy.readCount() >= start+n })
	}
}

// syncBuffer is a bytes.Buffer that is safe for concurrent use.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func TestNew_modelProfile(t *testing.T) {
	llmServer := startFakeLLM(t, "kei", nil)
	for _, endpoint := range []string{llmServer.URL, llmServer.URL + "/v1/"} {
		proxy := startFakeProxy(t, agentConfigBody(t, activeProfile("kei-model", endpoint)))
		before := metrics.ModelProfileRefreshCount.Value()
		agent := newModelAgent(t, proxy.path, io.Discard)
		if got := chat(t, agent); got != "kei/kei-model" {
			t.Errorf("endpoint %q: reply = %q, want kei/kei-model", endpoint, got)
		}
		if got := metrics.ModelProfileRefreshCount.Value() - before; got != 1 {
			t.Errorf("refresh count rose by %d, want 1", got)
		}
	}
}

func TestNew_failsWithoutProfile(t *testing.T) {
	// The env values must never be used for chat.
	t.Setenv("MODEL", "env-model")
	t.Setenv("LLAMA_CPP_PATH", "http://127.0.0.1:1")
	t.Setenv(runtimesocket.SocketPathEnv, "")
	with := func(key string, value any) map[string]any {
		p := activeProfile("kei-model", "http://llm.example:8000")
		p[key] = value
		return p
	}
	tests := []struct {
		name      string
		socket    string // used when noProxy
		noProxy   bool
		status    int
		profile   map[string]any
		wantIs    error
		wantText  string
		wantReads int
	}{
		{name: "no socket", noProxy: true, wantIs: ErrNoModelSocket, wantText: "KEI_RUNTIME_SOCKET_PATH"},
		{name: "unreachable", noProxy: true, socket: "./does-not-exist.sock", wantText: "proxy_unavailable"},
		{name: "proxy has no bundle", status: http.StatusServiceUnavailable, wantText: "proxy_error", wantReads: modelStartAttempts},
		{name: "unassigned", wantIs: ErrNoActiveProfile, wantText: "none is assigned", wantReads: 1},
		{name: "inactive", profile: with("status", "disabled"), wantIs: ErrNoActiveProfile, wantText: `status "disabled"`, wantReads: 1},
		{name: "no model", profile: with("model", ""), wantText: "names no model", wantReads: modelStartAttempts},
		{name: "no endpoint", profile: with("endpoint", ""), wantText: "not a plain http(s) URL", wantReads: modelStartAttempts},
		{name: "endpoint without scheme", profile: with("endpoint", "llm:8000"), wantText: "not a plain http(s) URL", wantReads: modelStartAttempts},
		{name: "endpoint with credentials", profile: with("endpoint", "http://user:hunter2@llm.example"), wantText: "not a plain http(s) URL", wantReads: modelStartAttempts},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			socket, reads := tt.socket, func() int { return 0 }
			if !tt.noProxy {
				proxy := startFakeProxy(t, agentConfigBody(t, tt.profile))
				if tt.status != 0 {
					proxy.set(tt.status, `{"error":{"code":"agent_config_unavailable"}}`)
				}
				socket, reads = proxy.path, proxy.readCount
			}
			t.Setenv("KEI_RUNTIME_TOKEN", "test-runtime-token")
			failures := metrics.ModelProfileRefreshFailCount.Value()
			var logs bytes.Buffer
			_, err := New(Config{
				SocketPath:     socket,
				KeiClient:      allowClient(),
				Logger:         slog.New(slog.NewTextHandler(&logs, nil)),
				modelRetryWait: time.Millisecond,
			})
			if err == nil {
				t.Fatal("New() error = nil, want an error")
			}
			if tt.wantIs != nil && !errors.Is(err, tt.wantIs) {
				t.Errorf("New() error = %v, want %v", err, tt.wantIs)
			}
			if !strings.Contains(err.Error(), tt.wantText) {
				t.Errorf("New() error = %v, want it to say %q", err, tt.wantText)
			}
			wantFails := int64(modelStartAttempts)
			if tt.wantIs != nil { // nothing read, or Kei's own answer
				wantFails = 0
			}
			if got := metrics.ModelProfileRefreshFailCount.Value() - failures; got != wantFails {
				t.Errorf("fail count rose by %d, want %d", got, wantFails)
			}
			if got := reads(); got != tt.wantReads {
				t.Errorf("profile reads = %d, want %d", got, tt.wantReads)
			}
			for _, secret := range []string{"test-runtime-token", "hunter2"} {
				if strings.Contains(logs.String()+err.Error(), secret) {
					t.Errorf("logs or error contain %q: %s %v", secret, logs.String(), err)
				}
			}
		})
	}
}

func TestNew_retriesUntilProxyIsReady(t *testing.T) {
	proxy := startFakeProxy(t, agentConfigBody(t, activeProfile("kei-model", "http://llm.example")))
	proxy.failFirst = 1
	before := metrics.ModelProfileRefreshFailCount.Value()
	agent, err := New(Config{SocketPath: proxy.path, KeiClient: allowClient(), modelRetryWait: time.Millisecond})
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	if got := agent.ModelName(); got != "kei-model" {
		t.Errorf("ModelName() = %q, want kei-model", got)
	}
	if got := metrics.ModelProfileRefreshFailCount.Value() - before; got != 1 {
		t.Errorf("fail count rose by %d, want 1", got)
	}
}

func TestWatchModel_swapAppliesToTheNextTurn(t *testing.T) {
	gate := make(chan struct{})
	oldLLM := startFakeLLM(t, "old", gate)
	newLLM := startFakeLLM(t, "new", nil)
	proxy := startFakeProxy(t, agentConfigBody(t, activeProfile("model-1", oldLLM.URL)))
	agent := newModelAgent(t, proxy.path, io.Discard)
	watchModel(t, agent, 5*time.Millisecond)

	inFlight := make(chan string, 1)
	go func() {
		got, err := agent.Chat(context.Background(), ChatRequest{SystemPrompt: "you are pedro", UserMessage: "viewer: hi"})
		if err != nil {
			got = "error: " + err.Error()
		}
		inFlight <- got
	}()
	<-oldLLM.entered

	proxy.set(http.StatusOK, agentConfigBody(t, activeProfile("model-2", newLLM.URL)))
	eventually(t, "the model swap", func() bool { return agent.ModelName() == "model-2" })
	if got := chat(t, agent); got != "new/model-2" {
		t.Errorf("next turn = %q, want new/model-2", got)
	}
	close(gate)
	if got := <-inFlight; got != "old/model-1" {
		t.Errorf("turn in progress = %q, want old/model-1", got)
	}
}

func TestWatchModel_backendUnavailableRereadsNow(t *testing.T) {
	down := startFakeLLM(t, "down", nil)
	downURL := down.URL
	down.Close()
	newLLM := startFakeLLM(t, "new", nil)
	proxy := startFakeProxy(t, agentConfigBody(t, activeProfile("model-1", downURL)))
	agent := newModelAgent(t, proxy.path, io.Discard)
	watchModel(t, agent, time.Hour)
	proxy.set(http.StatusOK, agentConfigBody(t, activeProfile("model-2", newLLM.URL)))

	_, err := agent.Chat(context.Background(), ChatRequest{SystemPrompt: "you are pedro", UserMessage: "viewer: hi"})
	if !errors.Is(err, ErrBackendUnavailable) {
		t.Fatalf("Chat() error = %v, want ErrBackendUnavailable", err)
	}
	eventually(t, "the model swap", func() bool { return agent.ModelName() == "model-2" })
	if got := chat(t, agent); got != "new/model-2" {
		t.Errorf("reply = %q, want new/model-2", got)
	}
}

func TestNew_profileThroughAuthorizationSocket(t *testing.T) {
	proxy := startFakeProxy(t, agentConfigBody(t, activeProfile("kei-model", "http://llm.example:8000")))
	agent, err := New(Config{SocketPath: proxy.path}) // no injected KeiClient
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	if got := agent.ModelName(); got != "kei-model" {
		t.Errorf("ModelName() = %q, want kei-model", got)
	}
}

func TestWatchModel_limitsRechecks(t *testing.T) {
	down := startFakeLLM(t, "down", nil)
	downURL := down.URL
	down.Close()
	proxy := startFakeProxy(t, agentConfigBody(t, activeProfile("model-1", downURL)))
	agent := newModelAgent(t, proxy.path, io.Discard)
	before := proxy.readCount()
	watchModel(t, agent, time.Hour)

	for range 3 {
		_, err := agent.Chat(context.Background(), ChatRequest{SystemPrompt: "you are pedro", UserMessage: "viewer: hi"})
		if !errors.Is(err, ErrBackendUnavailable) {
			t.Fatalf("Chat() error = %v, want ErrBackendUnavailable", err)
		}
		eventually(t, "the recheck request to be taken", func() bool { return len(agent.modelRecheck) == 0 })
	}
	eventually(t, "the first recheck", func() bool { return proxy.readCount() > before })
	if got := proxy.readCount() - before; got != 1 {
		t.Errorf("profile read %d times after 3 failed turns, want 1", got)
	}
}

func TestWatchModel_failedRefreshKeepsLastGood(t *testing.T) {
	incomplete := activeProfile("model-2", "")
	tests := []struct {
		name   string
		status int
		body   string
	}{
		{name: "proxy error", status: http.StatusServiceUnavailable, body: `{"error":{"code":"agent_config_unavailable"}}`},
		{name: "malformed", status: http.StatusOK, body: `nope`},
		{name: "incomplete", status: http.StatusOK, body: agentConfigBody(t, incomplete)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			keiLLM := startFakeLLM(t, "kei", nil)
			proxy := startFakeProxy(t, agentConfigBody(t, activeProfile("model-1", keiLLM.URL)))
			agent := newModelAgent(t, proxy.path, io.Discard)
			proxy.set(tt.status, tt.body)
			waitForReads := startWatch(t, agent, proxy)
			waitForReads(3)
			if got := chat(t, agent); got != "kei/model-1" {
				t.Errorf("reply = %q, want kei/model-1", got)
			}
		})
	}
}

func TestWatchModel_pausesWithoutActiveProfile(t *testing.T) {
	inactive := activeProfile("model-1", "http://llm.example")
	inactive["status"] = "disabled"
	tests := []struct {
		name    string
		profile map[string]any
	}{
		{name: "unassigned"},
		{name: "inactive", profile: inactive},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			keiLLM := startFakeLLM(t, "kei", nil)
			active := agentConfigBody(t, activeProfile("model-1", keiLLM.URL))
			proxy := startFakeProxy(t, active)
			logs := &syncBuffer{}
			t.Cleanup(func() { metrics.ChatPausedNoActiveProfile.Set(0) })
			agent := newModelAgent(t, proxy.path, logs)
			exec := agent.active.Load().exec
			waitForReads := startWatch(t, agent, proxy)
			chat(t, agent)
			calls := keiLLM.calls.Load()

			failures, swaps := metrics.ModelProfileRefreshFailCount.Value(), metrics.ModelSwapCount.Value()
			proxy.set(http.StatusOK, agentConfigBody(t, tt.profile))
			waitForReads(4) // several re-reads in the same state
			if got := metrics.ModelProfileRefreshFailCount.Value() - failures; got != 0 {
				t.Errorf("fail count rose by %d for an answered read, want 0", got)
			}
			_, err := agent.Chat(context.Background(), ChatRequest{SystemPrompt: "you are pedro", UserMessage: "viewer: hi"})
			if !errors.Is(err, ErrChatPaused) {
				t.Fatalf("Chat() error = %v, want ErrChatPaused", err)
			}
			if got := keiLLM.calls.Load(); got != calls {
				t.Errorf("model called %d times while paused, want 0", got-calls)
			}
			if got := metrics.ChatPausedNoActiveProfile.Value(); got != 1 {
				t.Errorf("paused gauge = %d, want 1", got)
			}

			// A failed read does not resume chat.
			proxy.set(http.StatusServiceUnavailable, `{}`)
			waitForReads(3)
			if _, err := agent.Chat(context.Background(), ChatRequest{UserMessage: "viewer: hi"}); !errors.Is(err, ErrChatPaused) {
				t.Fatalf("Chat() error = %v, want ErrChatPaused", err)
			}

			proxy.set(http.StatusOK, active)
			waitForReads(3)
			if got := chat(t, agent); got != "kei/model-1" {
				t.Errorf("reply after resume = %q, want kei/model-1", got)
			}
			if got := metrics.ChatPausedNoActiveProfile.Value(); got != 0 {
				t.Errorf("paused gauge = %d, want 0", got)
			}
			if agent.active.Load().exec != exec {
				t.Error("resuming the same model rebuilt its backend")
			}
			if got := metrics.ModelSwapCount.Value() - swaps; got != 0 {
				t.Errorf("swap count rose by %d for the same model, want 0", got)
			}
			for _, line := range []string{"chat paused until", "chat resumed"} {
				if got := strings.Count(logs.String(), line); got != 1 {
					t.Errorf("%q logged %d times, want 1", line, got)
				}
				if want := `level=WARN msg="pedro: ` + line; !strings.Contains(logs.String(), want) {
					t.Errorf("logs do not contain %q: %s", want, logs.String())
				}
			}
		})
	}
}

func TestWatchModel_pausedTurnRereadsNow(t *testing.T) {
	keiLLM := startFakeLLM(t, "kei", nil)
	proxy := startFakeProxy(t, agentConfigBody(t, activeProfile("model-1", keiLLM.URL)))
	agent := newModelAgent(t, proxy.path, io.Discard)
	proxy.set(http.StatusOK, agentConfigBody(t, nil))
	agent.refreshModel(context.Background())
	t.Cleanup(func() { metrics.ChatPausedNoActiveProfile.Set(0) })
	proxy.set(http.StatusOK, agentConfigBody(t, activeProfile("model-2", keiLLM.URL)))
	swaps := metrics.ModelSwapCount.Value()
	watchModel(t, agent, time.Hour)

	if _, err := agent.Chat(context.Background(), ChatRequest{UserMessage: "viewer: hi"}); !errors.Is(err, ErrChatPaused) {
		t.Fatalf("Chat() error = %v, want ErrChatPaused", err)
	}
	eventually(t, "the new profile", func() bool { return agent.ModelName() == "model-2" })
	if got := chat(t, agent); got != "kei/model-2" {
		t.Errorf("reply = %q, want kei/model-2", got)
	}
	eventually(t, "the swap to be counted", func() bool { return metrics.ModelSwapCount.Value() == swaps+1 })
}

func TestNew_noSocketSkipsSubprocessWarning(t *testing.T) {
	t.Setenv(runtimesocket.SocketPathEnv, "")
	for _, principal := range []string{"", "pedro-twitch"} {
		var logs bytes.Buffer
		_, err := New(Config{ServicePrincipal: principal, Logger: slog.New(slog.NewTextHandler(&logs, nil))})
		if !errors.Is(err, ErrNoModelSocket) {
			t.Errorf("principal %q: New() error = %v, want ErrNoModelSocket", principal, err)
		}
		if logs.Len() != 0 {
			t.Errorf("principal %q: logs = %q, want none", principal, logs.String())
		}
	}
}

func TestWatchModel_injectedBackendReturns(t *testing.T) {
	agent, _ := newTestAgent(t, &scriptedBackend{}, allowClient(), &fakeTool{name: "web_search"})
	done := make(chan struct{})
	go func() { defer close(done); agent.WatchModel(context.Background(), time.Millisecond) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("WatchModel() did not return with an injected backend")
	}
}

func TestOpenAIBaseURL(t *testing.T) {
	tests := []struct{ in, want string }{
		{"", ""},
		{"  ", ""},
		{"http://llm:8000", "http://llm:8000/v1"},
		{" http://llm:8000/ ", "http://llm:8000/v1"},
		{"http://llm:8000/v1", "http://llm:8000/v1"},
		{"http://llm:8000/v1/", "http://llm:8000/v1"},
	}
	for _, tt := range tests {
		if got := OpenAIBaseURL(tt.in); got != tt.want {
			t.Errorf("OpenAIBaseURL(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
}

func TestLoggableEndpoint(t *testing.T) {
	tests := []struct{ in, want string }{
		{"http://llm:8000/v1", "http://llm:8000/v1"},
		{"http://user:hunter2@llm:8000/v1?key=hunter2", "http://llm:8000/v1"},
		{"http://bad host\x7f", "(unparseable)"},
	}
	for _, tt := range tests {
		if got := loggableEndpoint(tt.in); got != tt.want {
			t.Errorf("loggableEndpoint(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
}

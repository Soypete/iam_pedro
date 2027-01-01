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
	p.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = io.WriteString(w, body)
}

func startFakeProxy(t *testing.T, body string) *fakeProxy {
	t.Helper()
	t.Setenv("KEI_RUNTIME_TOKEN", "test-runtime-token")
	// macOS caps socket paths near 104 bytes; t.TempDir() is too long.
	dir, err := os.MkdirTemp(".", "kei-")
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
}

func startFakeLLM(t *testing.T, name string, gate chan struct{}) *fakeLLM {
	t.Helper()
	f := &fakeLLM{entered: make(chan struct{}, 8)}
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Model string `json:"model"`
		}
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

func newModelAgent(t *testing.T, socketPath, endpoint string, logs io.Writer) *Agent {
	t.Helper()
	agent, err := New(Config{
		ModelEndpoint: endpoint,
		ModelName:     "env-model",
		SocketPath:    socketPath,
		KeiClient:     allowClient(),
		Logger:        slog.New(slog.NewTextHandler(logs, nil)),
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

func TestNew_modelSource(t *testing.T) {
	t.Setenv(runtimesocket.SocketPathEnv, "")
	envLLM := startFakeLLM(t, "env", nil)
	keiLLM := startFakeLLM(t, "kei", nil)
	with := func(key string, value any) map[string]any {
		p := activeProfile("kei-model", keiLLM.URL)
		p[key] = value
		return p
	}
	secretURL := strings.Replace(keiLLM.URL, "http://", "http://user:hunter2@", 1)

	tests := []struct {
		name    string
		noProxy bool
		socket  string // used with noProxy
		status  int
		profile map[string]any
		want    string
		source  string
	}{
		{name: "active profile", profile: activeProfile("kei-model", keiLLM.URL), want: "kei/kei-model", source: "kei_model_profile"},
		{name: "active profile with v1", profile: activeProfile("kei-model", keiLLM.URL+"/v1/"), want: "kei/kei-model", source: "kei_model_profile"},
		{name: "no socket", noProxy: true, want: "env/env-model", source: "env"},
		{name: "unreachable", noProxy: true, socket: "./does-not-exist.sock", want: "env/env-model", source: "env"},
		{name: "unassigned", want: "env/env-model", source: "env"},
		{name: "inactive", profile: with("status", "disabled"), want: "env/env-model", source: "env"},
		{name: "no model", profile: with("model", ""), want: "env/env-model", source: "env"},
		{name: "no endpoint", profile: with("endpoint", ""), want: "env/env-model", source: "env"},
		{name: "endpoint without scheme", profile: with("endpoint", "llm:8000"), want: "env/env-model", source: "env"},
		{name: "endpoint with credentials", profile: with("endpoint", secretURL), want: "env/env-model", source: "env"},
		{name: "proxy has no bundle", status: http.StatusServiceUnavailable, want: "env/env-model", source: "env"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			socket := tt.socket
			if !tt.noProxy {
				proxy := startFakeProxy(t, agentConfigBody(t, tt.profile))
				if tt.status != 0 {
					proxy.set(tt.status, `{"error":{"code":"agent_config_unavailable"}}`)
				}
				socket = proxy.path
			}
			refreshes, fallbacks := metrics.ModelProfileRefreshCount.Value(), metrics.ModelEnvFallbackCount.Value()
			failures := metrics.ModelProfileRefreshFailCount.Value()
			var logs bytes.Buffer
			agent := newModelAgent(t, socket, envLLM.URL, &logs)

			if got := chat(t, agent); got != tt.want {
				t.Errorf("reply = %q, want %q", got, tt.want)
			}
			if !strings.Contains(logs.String(), "source="+tt.source) {
				t.Errorf("logs do not name source %q: %s", tt.source, logs.String())
			}
			for _, secret := range []string{"test-runtime-token", "hunter2"} {
				if strings.Contains(logs.String(), secret) {
					t.Errorf("logs contain %q: %s", secret, logs.String())
				}
			}
			wantRefresh, wantFallback := int64(0), int64(1)
			if tt.source != "env" {
				wantRefresh, wantFallback = 1, 0
			}
			wantFail := wantFallback
			if socket == "" { // nothing to read
				wantFail = 0
			}
			if got := metrics.ModelProfileRefreshFailCount.Value() - failures; got != wantFail {
				t.Errorf("refresh fail count rose by %d, want %d", got, wantFail)
			}
			if got := metrics.ModelProfileRefreshCount.Value() - refreshes; got != wantRefresh {
				t.Errorf("refresh count rose by %d, want %d", got, wantRefresh)
			}
			if got := metrics.ModelEnvFallbackCount.Value() - fallbacks; got != wantFallback {
				t.Errorf("fallback count rose by %d, want %d", got, wantFallback)
			}
		})
	}
}

func TestNew_profileNeedsNoEnvModel(t *testing.T) {
	proxy := startFakeProxy(t, agentConfigBody(t, activeProfile("kei-model", "http://llm.example:8000")))
	agent, err := New(Config{SocketPath: proxy.path, KeiClient: allowClient()})
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	if got := agent.ModelName(); got != "kei-model" {
		t.Errorf("ModelName() = %q, want kei-model", got)
	}
}

func TestWatchModel_swapAppliesToTheNextTurn(t *testing.T) {
	gate := make(chan struct{})
	oldLLM := startFakeLLM(t, "old", gate)
	newLLM := startFakeLLM(t, "new", nil)
	proxy := startFakeProxy(t, agentConfigBody(t, activeProfile("model-1", oldLLM.URL)))
	agent := newModelAgent(t, proxy.path, "http://127.0.0.1:1", io.Discard)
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

func TestWatchModel_envStartMovesToProfile(t *testing.T) {
	envLLM := startFakeLLM(t, "env", nil)
	keiLLM := startFakeLLM(t, "kei", nil)
	proxy := startFakeProxy(t, agentConfigBody(t, nil))
	agent := newModelAgent(t, proxy.path, envLLM.URL, io.Discard)
	watchModel(t, agent, 5*time.Millisecond)

	proxy.set(http.StatusOK, agentConfigBody(t, activeProfile("kei-model", keiLLM.URL)))
	eventually(t, "the profile", func() bool { return agent.ModelName() == "kei-model" })
	if got := chat(t, agent); got != "kei/kei-model" {
		t.Errorf("reply = %q, want kei/kei-model", got)
	}
}

func TestWatchModel_backendUnavailableRereadsNow(t *testing.T) {
	down := startFakeLLM(t, "down", nil)
	downURL := down.URL
	down.Close()
	newLLM := startFakeLLM(t, "new", nil)
	proxy := startFakeProxy(t, agentConfigBody(t, activeProfile("model-1", downURL)))
	agent := newModelAgent(t, proxy.path, "http://127.0.0.1:1", io.Discard)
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

func TestNew_bothSourcesFailKeepsKeiReason(t *testing.T) {
	proxy := startFakeProxy(t, agentConfigBody(t, nil))
	_, err := New(Config{SocketPath: proxy.path, KeiClient: allowClient()})
	if err == nil || !strings.Contains(err.Error(), "LLAMA_CPP_PATH") || !errors.Is(err, errNoModelProfile) {
		t.Fatalf("New() error = %v, want the missing env value and errNoModelProfile", err)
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
	agent := newModelAgent(t, proxy.path, "http://127.0.0.1:1", io.Discard)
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
	inactive := activeProfile("model-2", "http://llm.example")
	inactive["status"] = "disabled"
	tests := []struct {
		name   string
		status int
		body   string
	}{
		{name: "proxy error", status: http.StatusServiceUnavailable, body: `{"error":{"code":"agent_config_unavailable"}}`},
		{name: "malformed", status: http.StatusOK, body: `nope`},
		{name: "unassigned", status: http.StatusOK, body: agentConfigBody(t, nil)},
		{name: "inactive", status: http.StatusOK, body: agentConfigBody(t, inactive)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			keiLLM := startFakeLLM(t, "kei", nil)
			proxy := startFakeProxy(t, agentConfigBody(t, activeProfile("model-1", keiLLM.URL)))
			agent := newModelAgent(t, proxy.path, "http://127.0.0.1:1", io.Discard)
			proxy.set(tt.status, tt.body)
			before := proxy.readCount()
			watchModel(t, agent, 5*time.Millisecond)
			// The third read starts only after two failed ones are handled.
			eventually(t, "failed re-reads", func() bool { return proxy.readCount() >= before+3 })
			if got := chat(t, agent); got != "kei/model-1" {
				t.Errorf("reply = %q, want kei/model-1", got)
			}
		})
	}
}

func TestWatchModel_withoutSocketReturns(t *testing.T) {
	t.Setenv(runtimesocket.SocketPathEnv, "")
	agent := newModelAgent(t, "", "http://127.0.0.1:1", io.Discard)
	done := make(chan struct{})
	go func() { defer close(done); agent.WatchModel(context.Background(), time.Millisecond) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("WatchModel() did not return without a socket")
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
		if got := LoggableEndpoint(tt.in); got != tt.want {
			t.Errorf("LoggableEndpoint(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
}

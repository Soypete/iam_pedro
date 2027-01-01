package pedro

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/haikeilabs/agentware/go/llm"
	"github.com/haikeilabs/agentware/go/tools"
)

// newHTTPAgent builds an agent on the real llm.NewBackend pointed at an
// httptest server, so the backend's own error wrapping is exercised.
func newHTTPAgent(t *testing.T, endpoint string) *Agent {
	t.Helper()
	backend, err := llm.NewBackend(llm.Config{BaseURL: endpoint, Model: "test-model"})
	if err != nil {
		t.Fatalf("NewBackend() error = %v", err)
	}
	agent, err := New(Config{
		Backend:   backend,
		KeiClient: allowClient(),
		Tools:     []tools.Tool{&fakeTool{name: "web_search"}},
	})
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	return agent
}

func TestChat_malformedToolCallIsModelOutput(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"","tool_calls":[{"id":"1","function":{"name":"web_search","arguments":"not json"}}]},"finish_reason":"tool_calls"}]}`))
	}))
	t.Cleanup(server.Close)
	agent := newHTTPAgent(t, server.URL)

	_, err := agent.Chat(context.Background(), ChatRequest{
		SystemPrompt: "you are pedro",
		UserMessage:  "viewer: hi",
	})
	if err == nil {
		t.Fatal("Chat() error = nil, want error")
	}
	if !errors.Is(err, ErrModelOutput) {
		t.Errorf("Chat() error = %v, want ErrModelOutput", err)
	}
	if !IsTurnFailure(err) {
		t.Errorf("IsTurnFailure(%v) = false, want true (the viewer gets an apology)", err)
	}
}

func TestChat_statusErrorIsBackendUnavailable(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	}))
	t.Cleanup(server.Close)
	agent := newHTTPAgent(t, server.URL)

	_, err := agent.Chat(context.Background(), ChatRequest{
		SystemPrompt: "you are pedro",
		UserMessage:  "viewer: hi",
	})
	if err == nil {
		t.Fatal("Chat() error = nil, want error")
	}
	if !errors.Is(err, ErrBackendUnavailable) {
		t.Errorf("Chat() error = %v, want ErrBackendUnavailable", err)
	}
	if IsTurnFailure(err) {
		t.Errorf("IsTurnFailure(%v) = true, want false (infrastructure failure)", err)
	}
}

func TestChat_closedServerIsBackendUnavailable(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	endpoint := server.URL
	server.Close()
	agent := newHTTPAgent(t, endpoint)

	_, err := agent.Chat(context.Background(), ChatRequest{
		SystemPrompt: "you are pedro",
		UserMessage:  "viewer: hi",
	})
	if err == nil {
		t.Fatal("Chat() error = nil, want error")
	}
	if !errors.Is(err, ErrBackendUnavailable) {
		t.Errorf("Chat() error = %v, want ErrBackendUnavailable", err)
	}
	if IsTurnFailure(err) {
		t.Errorf("IsTurnFailure(%v) = true, want false (infrastructure failure)", err)
	}
}

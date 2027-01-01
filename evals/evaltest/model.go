package evaltest

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/Soypete/twitch-llm-bot/evals"
)

// ModelName is the scripted model's name. It is a qwen name because the
// agent picks its tool-call format from it, and production runs qwen.
const ModelName = "qwen3.8-27b"

// Step is one scripted model response: a tool call, or the final reply.
type Step struct {
	Tool string         `json:"tool,omitempty"`
	Args map[string]any `json:"args,omitempty"`
	// Reply is the raw model output, before any cleaning.
	Reply string `json:"reply,omitempty"`
	// Reasoning is returned as reasoning_content next to Reply.
	Reasoning string `json:"reasoning,omitempty"`
}

// chatMessage is one message of a chat completion request.
type chatMessage struct {
	Role       string `json:"role"`
	Content    string `json:"content"`
	ToolCallID string `json:"tool_call_id"`
	ToolCalls  []struct {
		ID       string `json:"id"`
		Function struct {
			Name      string `json:"name"`
			Arguments string `json:"arguments"`
		} `json:"function"`
	} `json:"tool_calls"`
}

// chatRequest is what the agent sent the model.
type chatRequest struct {
	Model    string        `json:"model"`
	Messages []chatMessage `json:"messages"`
	Tools    []evals.Tool  `json:"tools"`
}

// scriptedModel is an OpenAI-compatible server that plays Steps in order and
// records every request. A request past the end of the script fails.
type scriptedModel struct {
	url string

	mu       sync.Mutex
	steps    []Step
	requests []chatRequest
	overrun  bool
}

func startModel(t testing.TB) *scriptedModel {
	t.Helper()
	m := &scriptedModel{}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/chat/completions", m.complete)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	m.url = srv.URL
	return m
}

// load replaces the script and forgets earlier requests.
func (m *scriptedModel) load(steps []Step) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.steps, m.requests, m.overrun = steps, nil, false
}

// finish returns the recorded requests. It fails unless the agent used the
// whole script and no more.
func (m *scriptedModel) finish() ([]chatRequest, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	switch {
	case m.overrun:
		return nil, fmt.Errorf("the agent called the model more often than the script has steps")
	case len(m.steps) > 0:
		return nil, fmt.Errorf("the agent stopped with %d scripted steps left", len(m.steps))
	}
	return m.requests, nil
}

func (m *scriptedModel) complete(w http.ResponseWriter, r *http.Request) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var req chatRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	m.requests = append(m.requests, req)
	if len(m.steps) == 0 {
		m.overrun = true
		http.Error(w, "script is over", http.StatusInternalServerError)
		return
	}
	step := m.steps[0]
	m.steps = m.steps[1:]

	message := map[string]any{"role": "assistant", "content": step.Reply}
	finish := "stop"
	if step.Reasoning != "" {
		message["reasoning_content"] = step.Reasoning
	}
	if step.Tool != "" {
		args, err := json.Marshal(step.Args)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		if step.Args == nil {
			args = []byte("{}")
		}
		finish = "tool_calls"
		message["tool_calls"] = []any{map[string]any{
			"id": fmt.Sprintf("call_%d", len(m.requests)), "type": "function",
			"function": map[string]any{"name": step.Tool, "arguments": string(args)},
		}}
	}
	respond(w, http.StatusOK, map[string]any{
		"choices": []any{map[string]any{"message": message, "finish_reason": finish}},
	})
}

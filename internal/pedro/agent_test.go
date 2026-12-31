package pedro

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/haikeilabs/agentware/go/kei/evaluator"
	"github.com/haikeilabs/agentware/go/kei/runtimesocket"
	"github.com/haikeilabs/agentware/go/llm"
	"github.com/haikeilabs/agentware/go/middleware"
	"github.com/haikeilabs/agentware/go/reasoning"
	"github.com/haikeilabs/agentware/go/tools"
)

type scriptedBackend struct {
	responses []*llm.Response
	err       error
	requests  []*llm.Request
}

func (b *scriptedBackend) Complete(_ context.Context, req *llm.Request) (*llm.Response, error) {
	if b.err != nil {
		return nil, b.err
	}
	snapshot := *req
	snapshot.Messages = append([]llm.Message(nil), req.Messages...)
	b.requests = append(b.requests, &snapshot)
	if len(b.responses) == 0 {
		return nil, errors.New("scriptedBackend: no more scripted responses")
	}
	resp := b.responses[0]
	b.responses = b.responses[1:]
	return resp, nil
}

func (b *scriptedBackend) SupportsNativeToolCalling() bool { return true }
func (b *scriptedBackend) ModelName() string               { return "test-model" }
func (b *scriptedBackend) ContextWindowSize() int          { return 0 }

type fakeTool struct {
	name   string
	calls  []map[string]any
	result *tools.Result
	err    error
}

func (f *fakeTool) Name() string        { return f.name }
func (f *fakeTool) Description() string { return "fake tool" }
func (f *fakeTool) Execute(_ context.Context, args map[string]any) (*tools.Result, error) {
	f.calls = append(f.calls, args)
	if f.err != nil {
		return nil, f.err
	}
	if f.result != nil {
		return f.result, nil
	}
	return &tools.Result{Success: true, Output: "ok"}, nil
}

// KeiScope makes fakeTool a GovernedTool so the agent registers it with a
// KeiToolRegistration and the Kei proxy evaluator lets it through the
// trusted-registry check.
func (f *fakeTool) KeiScope() tools.KeiScope {
	return tools.KeiScope{Source: "web", OperationClass: "read", Service: "web"}
}

// ungovernedTool is a Tool without a KeiScope, so the agent registers it
// without a KeiToolRegistration and the Kei proxy evaluator denies it as
// tool_not_registered before kei-proxy is asked.
type ungovernedTool struct {
	name  string
	calls int
}

func (u *ungovernedTool) Name() string        { return u.name }
func (u *ungovernedTool) Description() string { return "ungoverned tool" }
func (u *ungovernedTool) Execute(context.Context, map[string]any) (*tools.Result, error) {
	u.calls++
	return &tools.Result{Success: true, Output: "ok"}, nil
}

// stubKeiClient is an evaluator.Client that answers every authorize call
// with a fixed response, for allow-path tests that must not touch a real
// kei-proxy.
type stubKeiClient struct {
	response map[string]any
	err      error
	requests []evaluator.AuthorizeRequest
}

func (s *stubKeiClient) Authorize(_ context.Context, req evaluator.AuthorizeRequest) (map[string]any, error) {
	s.requests = append(s.requests, req)
	return s.response, s.err
}

// allowClient is a stub Kei client that allows every tool call, for tests
// that must not touch a real kei-proxy.
func allowClient() *stubKeiClient {
	return &stubKeiClient{response: map[string]any{"decision": "allow", "policy_id": "stub-allow"}}
}

func newTestAgent(t *testing.T, backend *scriptedBackend, client evaluator.Client, tool tools.Tool) (*Agent, *middleware.InMemoryAuditor) {
	t.Helper()
	auditor := middleware.NewInMemoryAuditor()
	agent, err := New(Config{
		Backend:   backend,
		KeiClient: client,
		Tools:     []tools.Tool{tool},
		Auditor:   auditor,
	})
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	return agent, auditor
}

func TestNew_validation(t *testing.T) {
	tests := []struct {
		name    string
		cfg     Config
		wantErr string
	}{
		{
			name:    "missing endpoint",
			cfg:     Config{ModelName: "model"},
			wantErr: "ModelEndpoint is required",
		},
		{
			name:    "missing model",
			cfg:     Config{ModelEndpoint: "http://localhost:8080"},
			wantErr: "ModelName is required",
		},
		{
			name: "injected backend skips endpoint validation",
			cfg:  Config{Backend: &scriptedBackend{}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := New(tt.cfg)
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("New() error = %v, want none", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("New() error = %v, want %q", err, tt.wantErr)
			}
		})
	}
}

func TestNew_logsKeiClientSelection(t *testing.T) {
	var buf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&buf, nil))
	_, err := New(Config{
		Backend:    &scriptedBackend{},
		SocketPath: "/nonexistent/kei-runtime.sock",
		Tools:      []tools.Tool{&fakeTool{name: "web_search"}},
		Logger:     logger,
	})
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	if !strings.Contains(buf.String(), "runtime socket") {
		t.Errorf("startup log = %q, want the socket client selection", buf.String())
	}
}

func TestNew_logsSubprocessFallback(t *testing.T) {
	t.Setenv("KEI_RUNTIME_SOCKET_PATH", "")
	var buf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&buf, nil))
	_, err := New(Config{
		Backend: &scriptedBackend{},
		Tools:   []tools.Tool{&fakeTool{name: "web_search"}},
		Logger:  logger,
	})
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	if !strings.Contains(buf.String(), "subprocess") {
		t.Errorf("startup log = %q, want the subprocess fallback warning", buf.String())
	}
}

func TestChat_plainReply(t *testing.T) {
	backend := &scriptedBackend{responses: []*llm.Response{{Content: "hello there"}}}
	agent, _ := newTestAgent(t, backend, allowClient(), &fakeTool{name: "web_search"})

	got, err := agent.Chat(context.Background(), ChatRequest{
		SystemPrompt: "you are pedro",
		UserMessage:  "viewer: hi pedro",
	})
	if err != nil {
		t.Fatalf("Chat() error = %v", err)
	}
	if got != "hello there" {
		t.Errorf("Chat() = %q, want %q", got, "hello there")
	}
	if len(backend.requests) != 1 {
		t.Fatalf("backend calls = %d, want 1", len(backend.requests))
	}
	msgs := backend.requests[0].Messages
	if len(msgs) != 2 || msgs[0].Role != llm.RoleSystem || msgs[0].Content != "you are pedro" {
		t.Errorf("messages[0] = %+v, want system prompt", msgs[0])
	}
	if msgs[1].Role != llm.RoleUser || msgs[1].Content != "viewer: hi pedro" {
		t.Errorf("messages[1] = %+v, want user message", msgs[1])
	}
}

func TestChat_historyIsPassed(t *testing.T) {
	backend := &scriptedBackend{responses: []*llm.Response{{Content: "again"}}}
	agent, _ := newTestAgent(t, backend, allowClient(), &fakeTool{name: "web_search"})

	history := []llm.Message{
		{Role: llm.RoleUser, Content: "earlier question"},
		{Role: llm.RoleAssistant, Content: "earlier answer"},
	}
	if _, err := agent.Chat(context.Background(), ChatRequest{
		SystemPrompt: "you are pedro",
		UserMessage:  "viewer: hi again",
		History:      history,
	}); err != nil {
		t.Fatalf("Chat() error = %v", err)
	}
	msgs := backend.requests[0].Messages
	if len(msgs) != 4 {
		t.Fatalf("messages = %d, want 4 (system + 2 history + user)", len(msgs))
	}
	if msgs[1].Content != "earlier question" || msgs[2].Content != "earlier answer" {
		t.Errorf("history not passed through: %+v", msgs[1:3])
	}
}

func TestChat_toolCallAllowed(t *testing.T) {
	tool := &fakeTool{name: "web_search"}
	backend := &scriptedBackend{responses: []*llm.Response{
		{ToolCalls: []llm.ToolCall{{ID: "call_1", Name: "web_search", Args: map[string]any{"query": "go 1.27"}}}},
		{Content: "Go 1.27 shipped last month."},
	}}
	agent, _ := newTestAgent(t, backend, allowClient(), tool)

	got, err := agent.Chat(context.Background(), ChatRequest{
		SystemPrompt: "you are pedro",
		UserMessage:  "viewer: what is new in go?",
		SessionID:    "msg-1",
		Viewer:       "viewer",
	})
	if err != nil {
		t.Fatalf("Chat() error = %v", err)
	}
	if got != "Go 1.27 shipped last month." {
		t.Errorf("Chat() = %q", got)
	}
	if len(tool.calls) != 1 {
		t.Fatalf("tool calls = %d, want 1", len(tool.calls))
	}
	if tool.calls[0]["query"] != "go 1.27" {
		t.Errorf("tool args = %v", tool.calls[0])
	}
	if len(backend.requests) != 2 {
		t.Errorf("backend calls = %d, want 2 (tool round + final)", len(backend.requests))
	}
	// The tool result must be fed back to the model.
	toolMsgs := backend.requests[1].Messages
	last := toolMsgs[len(toolMsgs)-1]
	if last.Role != llm.RoleTool {
		t.Errorf("last message before final round = %+v, want tool role", last)
	}
}

func TestChat_keiAllowPath(t *testing.T) {
	tool := &fakeTool{name: "web_search"}
	backend := &scriptedBackend{responses: []*llm.Response{
		{ToolCalls: []llm.ToolCall{{ID: "call_1", Name: "web_search", Args: map[string]any{"query": "go 1.27"}}}},
		{Content: "Go 1.27 shipped last month."},
	}}
	// Real Kei proxy evaluator over a stub client that allows: the tool
	// must actually run, not just be fed a denial.
	stub := &stubKeiClient{response: map[string]any{"decision": "allow", "policy_id": "stub-allow"}}
	auditor := middleware.NewInMemoryAuditor()
	agent, err := New(Config{
		Backend:   backend,
		KeiClient: stub,
		Tools:     []tools.Tool{tool},
		Auditor:   auditor,
	})
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}

	got, err := agent.Chat(context.Background(), ChatRequest{
		SystemPrompt: "you are pedro",
		UserMessage:  "viewer: what is new in go?",
	})
	if err != nil {
		t.Fatalf("Chat() error = %v", err)
	}
	if got != "Go 1.27 shipped last month." {
		t.Errorf("Chat() = %q", got)
	}
	if len(tool.calls) != 1 {
		t.Fatalf("tool calls = %d, want 1 (allowed by kei)", len(tool.calls))
	}
	if len(stub.requests) != 1 {
		t.Fatalf("authorize calls = %d, want 1", len(stub.requests))
	}
	req := stub.requests[0]
	if req.Tool != "web_search" {
		t.Errorf("authorize tool = %q, want web_search", req.Tool)
	}
	if req.Action != "read" {
		t.Errorf("authorize action = %q, want read (from the trusted registration)", req.Action)
	}
	records := auditor.Query(middleware.AuditFilter{})
	if len(records) != 1 {
		t.Fatalf("audit records = %d, want 1", len(records))
	}
	if records[0].Decision != string(middleware.ActionAllow) {
		t.Errorf("audit decision = %q, want allow", records[0].Decision)
	}
}

func TestChat_callerFromConfig(t *testing.T) {
	backend := &scriptedBackend{responses: []*llm.Response{
		{ToolCalls: []llm.ToolCall{{ID: "call_1", Name: "web_search", Args: map[string]any{"query": "go"}}}},
		{Content: "ok"},
	}}
	stub := &stubKeiClient{response: map[string]any{"decision": "allow"}}
	agent, err := New(Config{
		Backend:   backend,
		KeiClient: stub,
		Tools:     []tools.Tool{&fakeTool{name: "web_search"}},
		Subject:   "pedro-twitch",
		Source:    "twitch",
		Auditor:   middleware.NewInMemoryAuditor(),
	})
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}

	if _, err := agent.Chat(context.Background(), ChatRequest{
		SystemPrompt: "you are pedro",
		UserMessage:  "viewer: hi",
		SessionID:    "sess-1",
		Viewer:       "alice",
	}); err != nil {
		t.Fatalf("Chat() error = %v", err)
	}
	if len(stub.requests) != 1 {
		t.Fatalf("authorize calls = %d, want 1", len(stub.requests))
	}
	req := stub.requests[0]
	// Pedro's Kei identity comes from Config, never from the request.
	if req.UserID != "pedro-twitch" {
		t.Errorf("authorize user = %q, want pedro-twitch (from Config.Subject)", req.UserID)
	}
	if req.InvokingSubject != "pedro-twitch" {
		t.Errorf("invoking subject = %q, want pedro-twitch", req.InvokingSubject)
	}
	if req.Framework != "twitch" {
		t.Errorf("framework = %q, want twitch (from Config.Source)", req.Framework)
	}
}

func TestChat_subjectDefaultsToPrincipal(t *testing.T) {
	backend := &scriptedBackend{responses: []*llm.Response{
		{ToolCalls: []llm.ToolCall{{ID: "call_1", Name: "web_search", Args: map[string]any{"query": "go"}}}},
		{Content: "ok"},
	}}
	stub := &stubKeiClient{response: map[string]any{"decision": "allow"}}
	agent, err := New(Config{
		Backend:          backend,
		KeiClient:        stub,
		Tools:            []tools.Tool{&fakeTool{name: "web_search"}},
		ServicePrincipal: "pedro-sp",
		Auditor:          middleware.NewInMemoryAuditor(),
	})
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}

	if _, err := agent.Chat(context.Background(), ChatRequest{
		SystemPrompt: "you are pedro",
		UserMessage:  "viewer: hi",
	}); err != nil {
		t.Fatalf("Chat() error = %v", err)
	}
	if len(stub.requests) != 1 {
		t.Fatalf("authorize calls = %d, want 1", len(stub.requests))
	}
	if got := stub.requests[0].UserID; got != "pedro-sp" {
		t.Errorf("authorize user = %q, want pedro-sp (the service principal)", got)
	}
}

func TestNew_subjectFromPrincipalEnv(t *testing.T) {
	// No Config.ServicePrincipal: the agent resolves the principal from
	// the environment and uses it as the subject.
	t.Setenv(runtimesocket.ServicePrincipalNameEnv, "pedro-env-sp")
	backend := &scriptedBackend{responses: []*llm.Response{
		{ToolCalls: []llm.ToolCall{{ID: "call_1", Name: "web_search", Args: map[string]any{"query": "go"}}}},
		{Content: "ok"},
	}}
	stub := &stubKeiClient{response: map[string]any{"decision": "allow"}}
	agent, err := New(Config{
		Backend:   backend,
		KeiClient: stub,
		Tools:     []tools.Tool{&fakeTool{name: "web_search"}},
		Auditor:   middleware.NewInMemoryAuditor(),
	})
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}

	if _, err := agent.Chat(context.Background(), ChatRequest{
		SystemPrompt: "you are pedro",
		UserMessage:  "viewer: hi",
	}); err != nil {
		t.Fatalf("Chat() error = %v", err)
	}
	if len(stub.requests) != 1 {
		t.Fatalf("authorize calls = %d, want 1", len(stub.requests))
	}
	if got := stub.requests[0].UserID; got != "pedro-env-sp" {
		t.Errorf("authorize user = %q, want pedro-env-sp (from the environment)", got)
	}
}

func TestNew_servicePrincipalNameTrimmed(t *testing.T) {
	backend := &scriptedBackend{responses: []*llm.Response{
		{ToolCalls: []llm.ToolCall{{ID: "call_1", Name: "web_search", Args: map[string]any{"query": "go"}}}},
		{Content: "ok"},
	}}
	stub := &stubKeiClient{response: map[string]any{"decision": "allow"}}
	agent, err := New(Config{
		Backend:          backend,
		KeiClient:        stub,
		Tools:            []tools.Tool{&fakeTool{name: "web_search"}},
		ServicePrincipal: "  pedro-sp  ",
		Auditor:          middleware.NewInMemoryAuditor(),
	})
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}

	if _, err := agent.Chat(context.Background(), ChatRequest{
		SystemPrompt: "you are pedro",
		UserMessage:  "viewer: hi",
	}); err != nil {
		t.Fatalf("Chat() error = %v", err)
	}
	if len(stub.requests) != 1 {
		t.Fatalf("authorize calls = %d, want 1", len(stub.requests))
	}
	if got := stub.requests[0].UserID; got != "pedro-sp" {
		t.Errorf("authorize user = %q, want pedro-sp (trimmed)", got)
	}
}

func TestNew_rejectsIDOnlyPrincipal(t *testing.T) {
	t.Setenv(runtimesocket.ServicePrincipalIDEnv, "0b6f7f0e-0000-4000-8000-000000000001")
	_, err := New(Config{
		Backend:   &scriptedBackend{},
		KeiClient: &stubKeiClient{response: map[string]any{"decision": "allow"}},
	})
	if err == nil || !strings.Contains(err.Error(), runtimesocket.ServicePrincipalNameEnv) {
		t.Fatalf("New() error = %v, want a clear error naming %s", err, runtimesocket.ServicePrincipalNameEnv)
	}
}

func TestNew_rejectsNameAndIDPrincipal(t *testing.T) {
	t.Setenv(runtimesocket.ServicePrincipalIDEnv, "0b6f7f0e-0000-4000-8000-000000000001")
	_, err := New(Config{
		Backend:          &scriptedBackend{},
		KeiClient:        &stubKeiClient{response: map[string]any{"decision": "allow"}},
		ServicePrincipal: "pedro-sp",
	})
	if err == nil || !strings.Contains(err.Error(), "both set") {
		t.Fatalf("New() error = %v, want the both-set error", err)
	}
}

func TestChat_reasoningStripped(t *testing.T) {
	backend := &scriptedBackend{responses: []*llm.Response{
		{Content: "<thinking>let me think about this</thinking>\nhello there"},
	}}
	agent, _ := newTestAgent(t, backend, allowClient(), &fakeTool{name: "web_search"})

	got, err := agent.Chat(context.Background(), ChatRequest{
		SystemPrompt: "you are pedro",
		UserMessage:  "viewer: hi",
	})
	if err != nil {
		t.Fatalf("Chat() error = %v", err)
	}
	if got != "\nhello there" {
		t.Errorf("Chat() = %q, want reasoning stripped", got)
	}
}

func TestChat_reasoningCloseTagOnly(t *testing.T) {
	// qwen3.x (the pedrogpt default) emits the close think tag without the
	// opening one. The default adapter config must strip it, not fail
	// closed.
	backend := &scriptedBackend{responses: []*llm.Response{
		{Content: "let me think about this\n</think>\nhello there"},
	}}
	agent, _ := newTestAgent(t, backend, allowClient(), &fakeTool{name: "web_search"})

	got, err := agent.Chat(context.Background(), ChatRequest{
		SystemPrompt: "you are pedro",
		UserMessage:  "viewer: hi",
	})
	if err != nil {
		t.Fatalf("Chat() error = %v, want close-tag-only reasoning stripped", err)
	}
	if got != "\nhello there" {
		t.Errorf("Chat() = %q, want the reasoning stripped", got)
	}
}

func TestChat_reasoningExplicitOptionsUsedAsGiven(t *testing.T) {
	// A non-nil Config.Reasoning is used exactly as given: the zero value
	// has ImplicitOpen false, so close-tag-only output fails closed instead
	// of being stripped by the default.
	backend := &scriptedBackend{responses: []*llm.Response{
		{Content: "let me think about this\n</think>\nhello there"},
	}}
	agent, err := New(Config{
		Backend:   backend,
		KeiClient: allowClient(),
		Tools:     []tools.Tool{&fakeTool{name: "web_search"}},
		Reasoning: &reasoning.Options{},
	})
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}

	_, err = agent.Chat(context.Background(), ChatRequest{
		SystemPrompt: "you are pedro",
		UserMessage:  "viewer: hi",
	})
	if !errors.Is(err, ErrReasoningParse) {
		t.Fatalf("Chat() error = %v, want ErrReasoningParse (explicit options must not be overridden by the default)", err)
	}
}

func TestChat_reasoningParseFailure(t *testing.T) {
	backend := &scriptedBackend{responses: []*llm.Response{
		{Content: "<thinking>never closed"},
	}}
	agent, _ := newTestAgent(t, backend, allowClient(), &fakeTool{name: "web_search"})

	_, err := agent.Chat(context.Background(), ChatRequest{
		SystemPrompt: "you are pedro",
		UserMessage:  "viewer: hi",
	})
	if !errors.Is(err, ErrReasoningParse) {
		t.Fatalf("Chat() error = %v, want ErrReasoningParse", err)
	}
}

func TestChat_backendError(t *testing.T) {
	backend := &scriptedBackend{err: errors.New("llm down")}
	agent, _ := newTestAgent(t, backend, allowClient(), &fakeTool{name: "web_search"})

	_, err := agent.Chat(context.Background(), ChatRequest{
		SystemPrompt: "you are pedro",
		UserMessage:  "viewer: hi",
	})
	if err == nil {
		t.Fatal("Chat() error = nil, want error")
	}
}

func TestChat_toolDenied(t *testing.T) {
	tool := &fakeTool{name: "web_search"}
	backend := &scriptedBackend{responses: []*llm.Response{
		{ToolCalls: []llm.ToolCall{{ID: "call_1", Name: "web_search", Args: map[string]any{"query": "go"}}}},
		{Content: "I could not look that up right now."},
	}}
	denier := &stubKeiClient{response: map[string]any{"decision": "deny", "reason": "no permit"}}
	agent, auditor := newTestAgent(t, backend, denier, tool)

	got, err := agent.Chat(context.Background(), ChatRequest{
		SystemPrompt: "you are pedro",
		UserMessage:  "viewer: what is new in go?",
	})
	if err != nil {
		t.Fatalf("Chat() error = %v, want a reply even when the tool is denied", err)
	}
	if got != "I could not look that up right now." {
		t.Errorf("Chat() = %q", got)
	}
	if len(tool.calls) != 0 {
		t.Errorf("tool calls = %d, want 0 (denied)", len(tool.calls))
	}
	// The model gets a generic "tool unavailable", never the policy detail:
	// the detail could be repeated in public chat.
	toolMsgs := backend.requests[1].Messages
	last := toolMsgs[len(toolMsgs)-1]
	if last.Role != llm.RoleTool || !strings.Contains(last.Content, "tool unavailable") {
		t.Errorf("tool result fed back = %+v, want a generic tool unavailable", last)
	}
	if strings.Contains(last.Content, "no permit") {
		t.Errorf("tool result fed back = %+v, must not contain the policy detail", last)
	}
	// The full denial must still be audited.
	records := auditor.Query(middleware.AuditFilter{})
	if len(records) != 1 {
		t.Fatalf("audit records = %d, want 1", len(records))
	}
	if records[0].Decision != string(middleware.ActionDeny) {
		t.Errorf("audit decision = %q, want deny", records[0].Decision)
	}
	if records[0].ToolName != "web_search" {
		t.Errorf("audit tool = %q, want web_search", records[0].ToolName)
	}
	if !strings.Contains(records[0].Error, "no permit") {
		t.Errorf("audit error = %q, want the full policy detail", records[0].Error)
	}
}

func TestChat_keiUnreachable(t *testing.T) {
	tool := &fakeTool{name: "web_search"}
	backend := &scriptedBackend{responses: []*llm.Response{
		{ToolCalls: []llm.ToolCall{{ID: "call_1", Name: "web_search", Args: map[string]any{"query": "go"}}}},
		{Content: "Sorry, I cannot check that right now."},
	}}
	// A token must be present so the failure is the missing socket itself
	// (proxy_unavailable/proxy_error), not a missing_token refusal.
	t.Setenv("KEI_RUNTIME_TOKEN", "test-token")
	// Real Kei proxy evaluator pointed at a socket that does not exist:
	// every authorize call fails closed.
	auditor := middleware.NewInMemoryAuditor()
	agent, err := New(Config{
		Backend:    backend,
		SocketPath: "/nonexistent/kei-runtime.sock",
		Tools:      []tools.Tool{tool},
		Auditor:    auditor,
	})
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}

	got, err := agent.Chat(context.Background(), ChatRequest{
		SystemPrompt: "you are pedro",
		UserMessage:  "viewer: what is new in go?",
	})
	if err != nil {
		t.Fatalf("Chat() error = %v, want a reply even when kei-proxy is unreachable", err)
	}
	if got != "Sorry, I cannot check that right now." {
		t.Errorf("Chat() = %q", got)
	}
	if len(tool.calls) != 0 {
		t.Errorf("tool calls = %d, want 0 (kei unreachable)", len(tool.calls))
	}
	// The model gets the same generic text as any other failure, never the
	// proxy detail: the detail could be repeated in public chat.
	toolMsgs := backend.requests[1].Messages
	last := toolMsgs[len(toolMsgs)-1]
	if last.Role != llm.RoleTool || !strings.Contains(last.Content, "tool unavailable") {
		t.Errorf("tool result fed back = %+v, want a generic tool unavailable", last)
	}
	for _, detail := range []string{"proxy_unavailable", "proxy_error", "denied by policy", "/nonexistent/kei-runtime.sock"} {
		if strings.Contains(last.Content, detail) {
			t.Errorf("tool result fed back = %+v, must not contain %q", last, detail)
		}
	}
	records := auditor.Query(middleware.AuditFilter{})
	if len(records) != 1 {
		t.Fatalf("audit records = %d, want 1", len(records))
	}
	if records[0].Decision != string(middleware.ActionDeny) {
		t.Errorf("audit decision = %q, want deny", records[0].Decision)
	}
	// The denial must be a proxy failure, not the trusted-registry check:
	// the tool is registered, so the call reached the (missing) socket.
	if !strings.Contains(records[0].Error, "proxy_unavailable") && !strings.Contains(records[0].Error, "proxy_error") {
		t.Errorf("audit error = %q, want a proxy_unavailable/proxy_error reason", records[0].Error)
	}
}

// errorTool fails with a detail that must never reach the model.
type errorTool struct{ name string }

func (e *errorTool) Name() string        { return e.name }
func (e *errorTool) Description() string { return "tool that errors" }
func (e *errorTool) Execute(context.Context, map[string]any) (*tools.Result, error) {
	return nil, errors.New("upstream search API returned 500")
}

func (e *errorTool) KeiScope() tools.KeiScope {
	return tools.KeiScope{Source: "web", OperationClass: "read", Service: "web"}
}

func TestChat_toolErrorIsGeneric(t *testing.T) {
	tool := &errorTool{name: "web_search"}
	backend := &scriptedBackend{responses: []*llm.Response{
		{ToolCalls: []llm.ToolCall{{ID: "call_1", Name: "web_search", Args: map[string]any{"query": "go"}}}},
		{Content: "I could not look that up right now."},
	}}
	agent, _ := newTestAgent(t, backend, allowClient(), tool)

	got, err := agent.Chat(context.Background(), ChatRequest{
		SystemPrompt: "you are pedro",
		UserMessage:  "viewer: what is new in go?",
	})
	if err != nil {
		t.Fatalf("Chat() error = %v, want a reply even when the tool errors", err)
	}
	if got != "I could not look that up right now." {
		t.Errorf("Chat() = %q", got)
	}
	toolMsgs := backend.requests[1].Messages
	last := toolMsgs[len(toolMsgs)-1]
	if last.Role != llm.RoleTool || !strings.Contains(last.Content, "tool unavailable") {
		t.Errorf("tool result fed back = %+v, want a generic tool unavailable", last)
	}
	if strings.Contains(last.Content, "500") {
		t.Errorf("tool result fed back = %+v, must not contain the tool error detail", last)
	}
}

func TestChat_toolNotRegistered(t *testing.T) {
	tool := &ungovernedTool{name: "web_search"}
	backend := &scriptedBackend{responses: []*llm.Response{
		{ToolCalls: []llm.ToolCall{{ID: "call_1", Name: "web_search", Args: map[string]any{"query": "go"}}}},
		{Content: "I could not look that up right now."},
	}}
	// Real Kei proxy evaluator: a tool without a KeiToolRegistration is
	// denied as tool_not_registered before kei-proxy is ever asked.
	auditor := middleware.NewInMemoryAuditor()
	agent, err := New(Config{
		Backend:    backend,
		SocketPath: "/nonexistent/kei-runtime.sock",
		Tools:      []tools.Tool{tool},
		Auditor:    auditor,
	})
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}

	got, err := agent.Chat(context.Background(), ChatRequest{
		SystemPrompt: "you are pedro",
		UserMessage:  "viewer: what is new in go?",
	})
	if err != nil {
		t.Fatalf("Chat() error = %v, want a reply even when the tool is not registered", err)
	}
	if got != "I could not look that up right now." {
		t.Errorf("Chat() = %q", got)
	}
	if tool.calls != 0 {
		t.Errorf("tool calls = %d, want 0 (not registered)", tool.calls)
	}
	records := auditor.Query(middleware.AuditFilter{})
	if len(records) != 1 {
		t.Fatalf("audit records = %d, want 1", len(records))
	}
	if records[0].Decision != string(middleware.ActionDeny) {
		t.Errorf("audit decision = %q, want deny", records[0].Decision)
	}
	if !strings.Contains(records[0].Error, "not in the trusted tool registry") {
		t.Errorf("audit error = %q, want a tool_not_registered reason", records[0].Error)
	}
}

func TestChat_iterationLimit(t *testing.T) {
	tool := &fakeTool{name: "web_search"}
	backend := &scriptedBackend{responses: []*llm.Response{
		{ToolCalls: []llm.ToolCall{{ID: "c1", Name: "web_search", Args: map[string]any{"query": "a"}}}},
		{ToolCalls: []llm.ToolCall{{ID: "c2", Name: "web_search", Args: map[string]any{"query": "b"}}}},
		{ToolCalls: []llm.ToolCall{{ID: "c3", Name: "web_search", Args: map[string]any{"query": "c"}}}},
	}}
	agent, err := New(Config{
		Backend:       backend,
		KeiClient:     allowClient(),
		Tools:         []tools.Tool{tool},
		MaxIterations: 2,
		Auditor:       middleware.NewInMemoryAuditor(),
	})
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}

	_, err = agent.Chat(context.Background(), ChatRequest{
		SystemPrompt: "you are pedro",
		UserMessage:  "viewer: hi",
	})
	if !errors.Is(err, ErrIterationLimit) {
		t.Fatalf("Chat() error = %v, want ErrIterationLimit", err)
	}
	if len(tool.calls) != 2 {
		t.Errorf("tool calls = %d, want 2 (capped by MaxIterations)", len(tool.calls))
	}
}

func TestChat_turnTimeout(t *testing.T) {
	// A backend that never returns: the per-turn timeout must end the turn
	// with a context.DeadlineExceeded error.
	backend := &blockingBackend{}
	agent, err := New(Config{
		Backend:     backend,
		KeiClient:   allowClient(),
		Tools:       []tools.Tool{&fakeTool{name: "web_search"}},
		TurnTimeout: 50 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}

	_, err = agent.Chat(context.Background(), ChatRequest{
		SystemPrompt: "you are pedro",
		UserMessage:  "viewer: hi",
	})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Chat() error = %v, want context.DeadlineExceeded", err)
	}
}

// blockingBackend blocks until the context is done, so a turn only ends via
// the agent's per-turn timeout.
type blockingBackend struct{}

func (b *blockingBackend) Complete(ctx context.Context, _ *llm.Request) (*llm.Response, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}
func (b *blockingBackend) SupportsNativeToolCalling() bool { return true }
func (b *blockingBackend) ModelName() string               { return "test-model" }
func (b *blockingBackend) ContextWindowSize() int          { return 0 }

func TestChat_backendErrorIsNotTurnFailure(t *testing.T) {
	// A transport error (the LLM endpoint is down) is an infrastructure
	// failure: it surfaces as ErrBackendUnavailable, NOT as a turn
	// failure, so callers log it at Error and count it as a failed
	// generation.
	backend := &scriptedBackend{err: &url.Error{Op: "Post", URL: "http://llm/v1/chat/completions", Err: errors.New("connection refused")}}
	agent, _ := newTestAgent(t, backend, allowClient(), &fakeTool{name: "web_search"})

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
		t.Errorf("IsTurnFailure(%v) = true, want false (infrastructure failure, not an apology)", err)
	}
}

type nilResultExecutor struct{}

func (nilResultExecutor) Execute(context.Context, string, map[string]any) (*tools.Result, error) {
	return nil, nil
}

func TestGenericFailExecutor_nilResultIsFailure(t *testing.T) {
	g := genericFailExecutor{inner: nilResultExecutor{}, logger: slog.Default()}
	res, err := g.Execute(context.Background(), "web_search", nil)
	if err != nil {
		t.Fatalf("Execute() error = %v, want a genericized result", err)
	}
	if res == nil || res.Success {
		t.Fatalf("Execute() = %+v, want an unsuccessful result", res)
	}
	if res.Error != genericToolUnavailable {
		t.Errorf("Error = %q, want %q", res.Error, genericToolUnavailable)
	}
}

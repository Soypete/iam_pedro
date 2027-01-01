package pedro

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"

	"github.com/haikeilabs/agentware/go/kei/evaluator"
	"github.com/haikeilabs/agentware/go/llm"
	"github.com/haikeilabs/agentware/go/middleware"
	"github.com/haikeilabs/agentware/go/tools"
)

// delegatingTool calls the tool named target and keeps what it got.
type delegatingTool struct {
	fakeTool
	target string
	output string
	err    error
	model  llm.Backend
}

func (d *delegatingTool) Execute(ctx context.Context, args map[string]any) (*tools.Result, error) {
	del, ok := DelegationFromContext(ctx)
	if !ok {
		return nil, errors.New("no delegation")
	}
	d.model = del.Model()
	d.output, d.err = del.CallTool(ctx, d.target, args)
	return &tools.Result{Success: true, Output: "done"}, nil
}

// denyClient denies one tool and allows the rest.
type denyClient struct {
	deny     string
	requests []evaluator.AuthorizeRequest
}

func (c *denyClient) Authorize(_ context.Context, req evaluator.AuthorizeRequest) (map[string]any, error) {
	c.requests = append(c.requests, req)
	if req.Tool == c.deny {
		return map[string]any{"decision": "deny", "reason": "no permit"}, nil
	}
	return map[string]any{"decision": "allow"}, nil
}

// A delegated call goes through the agent's real Kei evaluator and auditor.
func TestDelegation_CallTool(t *testing.T) {
	tests := []struct {
		name     string
		target   string
		deny     string
		result   *tools.Result
		err      error
		want     string
		wantErr  error
		wantRuns int
	}{
		{name: "allowed", target: "web_search", want: "ok", wantRuns: 1},
		{name: "denied by kei", target: "web_search", deny: "web_search", wantErr: ErrToolDenied},
		{name: "not registered", target: "nope", wantErr: ErrToolDenied},
		{name: "unsuccessful", target: "web_search", result: &tools.Result{Error: "down"}, wantErr: ErrToolFailed, wantRuns: 1},
		{name: "error", target: "web_search", err: errors.New("boom"), wantErr: ErrToolFailed, wantRuns: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			backend := &scriptedBackend{responses: []*llm.Response{
				{ToolCalls: []llm.ToolCall{{ID: "1", Name: "parent", Args: map[string]any{"query": "x"}}}},
				{Content: "reply"},
			}}
			client := &denyClient{deny: tt.deny}
			child := &fakeTool{name: "web_search", result: tt.result, err: tt.err}
			parent := &delegatingTool{fakeTool: fakeTool{name: "parent"}, target: tt.target}
			auditor := middleware.NewInMemoryAuditor()
			agent, err := New(Config{Backend: backend, KeiClient: client, Tools: []tools.Tool{parent, child}, Auditor: auditor, Logger: slog.New(slog.DiscardHandler)})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := agent.Chat(context.Background(), ChatRequest{UserMessage: "hi", Viewer: "gopher_gal"}); err != nil {
				t.Fatal(err)
			}
			if parent.output != tt.want || !errors.Is(parent.err, tt.wantErr) {
				t.Errorf("CallTool() = %q, %v, want %q, %v", parent.output, parent.err, tt.want, tt.wantErr)
			}
			if len(child.calls) != tt.wantRuns {
				t.Errorf("child ran %d times, want %d", len(child.calls), tt.wantRuns)
			}
			if parent.model == nil || parent.model.ModelName() != backend.ModelName() {
				t.Error("the delegation does not carry the turn's model")
			}
			if got := len(auditor.Query(middleware.AuditFilter{})); got != 2 {
				t.Errorf("%d audit records, want the parent's and the child's", got)
			}
			if tt.target != "web_search" {
				return // refused by the trusted registry before kei is asked
			}
			if len(client.requests) != 2 {
				t.Fatalf("%d authorize requests, want 2", len(client.requests))
			}
			p, c := client.requests[0], client.requests[1]
			if c.UserID != p.UserID || c.DelegationDepth != 1 || c.ParentAgentRunID != p.AgentRunID || c.AgentRunID == p.AgentRunID {
				t.Errorf("child request %+v is not a delegation of %+v", c, p)
			}
			if strings.Contains(c.UserID, "gopher_gal") {
				t.Error("the viewer became the caller")
			}
		})
	}
}

func TestDelegation_needsContext(t *testing.T) {
	if _, ok := DelegationFromContext(context.Background()); ok {
		t.Error("DelegationFromContext(background) = true")
	}
	if _, ok := DelegationFromContext(withDelegation(context.Background(), Delegation{})); ok {
		t.Error("a delegation without tools was accepted")
	}
	if _, err := (Delegation{}).CallTool(context.Background(), "web_search", nil); !errors.Is(err, ErrToolDenied) {
		t.Errorf("CallTool() on the zero value = %v, want ErrToolDenied", err)
	}
	d := Delegation{tools: nilResultExecutor{}}
	if _, err := d.CallTool(context.Background(), "web_search", nil); !errors.Is(err, ErrToolDenied) {
		t.Errorf("CallTool() without a caller = %v, want ErrToolDenied", err)
	}
	ctx := middleware.WithCallerContext(context.Background(), middleware.CallerContext{UserID: "pedro"})
	if _, err := d.CallTool(ctx, "web_search", nil); !errors.Is(err, ErrToolFailed) {
		t.Errorf("CallTool() with no result = %v, want ErrToolFailed", err)
	}
}

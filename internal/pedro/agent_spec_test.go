package pedro

import (
	"context"
	"errors"
	"testing"

	"github.com/haikeilabs/agentware/go/llm"
	"github.com/haikeilabs/agentware/go/middleware"
	"github.com/haikeilabs/agentware/go/tools"
	"github.com/haikeilabs/agentware/go/toolspec"
)

// specTool is a SpecTool fake: it records the caller context it ran with.
type specTool struct {
	name    string
	spec    toolspec.ToolSpec
	callers []middleware.CallerContext
}

func (s *specTool) Name() string        { return s.name }
func (s *specTool) Description() string { return "spec tool" }
func (s *specTool) Execute(ctx context.Context, _ map[string]any) (*tools.Result, error) {
	caller, _ := middleware.CallerFromContext(ctx)
	s.callers = append(s.callers, caller)
	return &tools.Result{Success: true, Output: "ok"}, nil
}
func (s *specTool) ToolSpec() toolspec.ToolSpec { return s.spec }

func newSpecTool(name string) *specTool {
	return &specTool{name: name, spec: toolspec.ToolSpec{
		Name:           name,
		Description:    "spec tool",
		Service:        "info",
		Source:         "info",
		OperationClass: "read",
		Route: &toolspec.Route{HarnessExecutor: &toolspec.HarnessExecutor{
			Executor: "pedro", Registration: name,
		}},
	}}
}

type fakeRegistrar struct {
	sent [][]toolspec.ToolSpec
	err  error
}

func (f *fakeRegistrar) Send(_ context.Context, specs []toolspec.ToolSpec) error {
	f.sent = append(f.sent, specs)
	return f.err
}

func TestNew_registersSpecToolManifest(t *testing.T) {
	tests := []struct {
		name      string
		tools     []tools.Tool
		regErr    error
		wantSends int
	}{
		{name: "spec tools are sent once", tools: []tools.Tool{newSpecTool("info_lookup"), newSpecTool("github_read")}, wantSends: 1},
		{name: "a failed registration is not fatal", tools: []tools.Tool{newSpecTool("info_lookup")}, regErr: errors.New("kei-proxy down"), wantSends: 1},
		{name: "no spec tools sends nothing", tools: []tools.Tool{&fakeTool{name: "web_search"}}, wantSends: 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			reg := &fakeRegistrar{err: tt.regErr}
			_, err := New(Config{
				Backend:       &scriptedBackend{},
				KeiClient:     allowClient(),
				Tools:         tt.tools,
				ToolRegistrar: reg,
			})
			if err != nil {
				t.Fatalf("New() error = %v", err)
			}
			if len(reg.sent) != tt.wantSends {
				t.Fatalf("registrar sends = %d, want %d", len(reg.sent), tt.wantSends)
			}
			if tt.wantSends == 1 {
				var specTools int
				for _, tl := range tt.tools {
					if _, ok := tl.(SpecTool); ok {
						specTools++
					}
				}
				if len(reg.sent[0]) != specTools {
					t.Fatalf("manifest has %d tools, want %d", len(reg.sent[0]), specTools)
				}
			}
		})
	}
}

func TestNew_rejectsSpecNameMismatch(t *testing.T) {
	tool := newSpecTool("info_lookup")
	tool.spec.Name = "other"
	_, err := New(Config{Backend: &scriptedBackend{}, KeiClient: allowClient(), Tools: []tools.Tool{tool}, ToolRegistrar: &fakeRegistrar{}})
	if err == nil {
		t.Fatal("New() error = nil, want a name mismatch error")
	}
}

func TestChat_specToolGetsChannelFromCaller(t *testing.T) {
	tool := newSpecTool("info_lookup")
	backend := &scriptedBackend{responses: []*llm.Response{
		{ToolCalls: []llm.ToolCall{{ID: "c1", Name: "info_lookup", Args: map[string]any{"topic": "links", "channel": "someoneelse"}}}},
		{Content: "done"},
	}}
	agent, err := New(Config{
		Backend:       backend,
		KeiClient:     allowClient(),
		Tools:         []tools.Tool{tool},
		Channel:       "soypetetech",
		ToolRegistrar: &fakeRegistrar{},
	})
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	if _, err := agent.Chat(context.Background(), ChatRequest{UserMessage: "hi", Viewer: "viewer1"}); err != nil {
		t.Fatalf("Chat() error = %v", err)
	}
	if len(tool.callers) != 1 {
		t.Fatalf("tool calls = %d, want 1", len(tool.callers))
	}
	md := tool.callers[0].Metadata
	if md[ChannelMetadataKey] != "soypetetech" {
		t.Errorf("caller channel = %q, want soypetetech", md[ChannelMetadataKey])
	}
	if md["viewer"] != "viewer1" {
		t.Errorf("caller viewer = %q, want viewer1", md["viewer"])
	}
}

func TestNew_optionsOverrideConfig(t *testing.T) {
	tool := newSpecTool("info_lookup")
	reg := &fakeRegistrar{}
	agent, err := New(Config{
		Backend:       &scriptedBackend{},
		KeiClient:     allowClient(),
		Tools:         []tools.Tool{&fakeTool{name: "web_search"}},
		ToolRegistrar: reg,
	}, WithTools(tool), WithChannel("soypetetech"))
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	if agent.channel != "soypetetech" {
		t.Errorf("channel = %q, want soypetetech", agent.channel)
	}
	if len(reg.sent) != 1 || len(reg.sent[0]) != 1 || reg.sent[0][0].Name != "info_lookup" {
		t.Errorf("registered %v, want only info_lookup", reg.sent)
	}
}

func TestNew_zeroOptionIsIgnored(t *testing.T) {
	agent, err := New(Config{Backend: &scriptedBackend{}, KeiClient: allowClient(), Channel: "soypetetech"}, Option{})
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	if agent.channel != "soypetetech" {
		t.Errorf("channel = %q, want soypetetech", agent.channel)
	}
}

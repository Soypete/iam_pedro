package pedro

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/Soypete/twitch-llm-bot/metrics"

	"github.com/haikeilabs/agentware/go/kei/evaluator"
	"github.com/haikeilabs/agentware/go/kei/runtimesocket"
	"github.com/haikeilabs/agentware/go/kei/toolsync"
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

// fakeRegistrar fails its first len(errs) sends with those errors, then
// succeeds.
type fakeRegistrar struct {
	sent [][]toolspec.ToolSpec
	errs []error
}

func (f *fakeRegistrar) Send(_ context.Context, specs []toolspec.ToolSpec) error {
	f.sent = append(f.sent, specs)
	if n := len(f.sent); n <= len(f.errs) {
		return f.errs[n-1]
	}
	return nil
}

func TestNew_doesNotRegister(t *testing.T) {
	reg := &fakeRegistrar{}
	if _, err := New(Config{Backend: &scriptedBackend{}, KeiClient: allowClient(), Tools: []tools.Tool{newSpecTool("info_lookup")}, ToolRegistrar: reg}); err != nil {
		t.Fatalf("New() error = %v", err)
	}
	if len(reg.sent) != 0 {
		t.Fatalf("New sent %d manifests, want 0 (RegisterTools registers)", len(reg.sent))
	}
}

func TestAgent_RegisterTools(t *testing.T) {
	down := errors.New("kei-proxy down")
	tests := []struct {
		name        string
		tools       []tools.Tool
		noRegistrar bool
		errs        []error
		wantErr     error
		wantSends   int
		wantOK      int
		wantFail    int
	}{
		{name: "spec tools are sent once", tools: []tools.Tool{newSpecTool("info_lookup"), newSpecTool("github_read")}, wantSends: 1, wantOK: 1},
		{name: "retries until kei-proxy accepts", tools: []tools.Tool{newSpecTool("info_lookup")}, errs: []error{down, down}, wantSends: 3, wantOK: 1, wantFail: 2},
		{name: "no spec tools sends nothing", tools: []tools.Tool{&fakeTool{name: "web_search"}}},
		{name: "spec tools without a registrar", tools: []tools.Tool{newSpecTool("info_lookup")}, noRegistrar: true, wantErr: ErrNoToolRegistrar, wantFail: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			reg := &fakeRegistrar{errs: tt.errs}
			cfg := Config{
				Backend:                &scriptedBackend{},
				KeiClient:              allowClient(),
				Tools:                  tt.tools,
				ToolRegistrar:          reg,
				ToolRegisterMinBackoff: time.Millisecond,
				ToolRegisterMaxBackoff: 2 * time.Millisecond,
			}
			if tt.noRegistrar {
				cfg.ToolRegistrar = nil
			}
			agent, err := New(cfg)
			if err != nil {
				t.Fatalf("New() error = %v", err)
			}
			okBefore, failBefore := expvarInt(t, metrics.ToolRegistrationSuccessCount), expvarInt(t, metrics.ToolRegistrationFailCount)
			err = agent.RegisterTools(context.Background())
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("RegisterTools() error = %v, want %v", err, tt.wantErr)
			}
			if len(reg.sent) != tt.wantSends {
				t.Fatalf("registrar sends = %d, want %d", len(reg.sent), tt.wantSends)
			}
			if got := expvarInt(t, metrics.ToolRegistrationSuccessCount) - okBefore; got != tt.wantOK {
				t.Errorf("success metric += %d, want %d", got, tt.wantOK)
			}
			if got := expvarInt(t, metrics.ToolRegistrationFailCount) - failBefore; got != tt.wantFail {
				t.Errorf("fail metric += %d, want %d", got, tt.wantFail)
			}
			for _, sent := range reg.sent {
				var specTools int
				for _, tl := range tt.tools {
					if _, ok := tl.(SpecTool); ok {
						specTools++
					}
				}
				if len(sent) != specTools {
					t.Fatalf("manifest has %d tools, want %d", len(sent), specTools)
				}
			}
		})
	}
}

func TestAgent_RegisterTools_stopsWhenContextEnds(t *testing.T) {
	reg := &fakeRegistrar{errs: []error{errors.New("down"), errors.New("down"), errors.New("down")}}
	agent, err := New(Config{
		Backend: &scriptedBackend{}, KeiClient: allowClient(),
		Tools:                  []tools.Tool{newSpecTool("info_lookup")},
		ToolRegistrar:          reg,
		ToolRegisterMinBackoff: time.Hour,
	})
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	err = agent.RegisterTools(ctx)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("RegisterTools() error = %v, want context.DeadlineExceeded", err)
	}
	if len(reg.sent) != 1 {
		t.Fatalf("registrar sends = %d, want 1", len(reg.sent))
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
	if err := agent.RegisterTools(context.Background()); err != nil {
		t.Fatalf("RegisterTools() error = %v", err)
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

func TestRegistrationFromSpec_harnessTool(t *testing.T) {
	got := registrationFromSpec(newSpecTool("info_lookup").spec)
	want := tools.KeiToolRegistration{
		Service:        "info",
		Source:         "info",
		OperationClass: "read",
		Route: tools.ToolRoute{HarnessExecutor: &tools.HarnessExecutorRoute{
			Executor: "pedro", Registration: "info_lookup",
		}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("registrationFromSpec() = %+v, want %+v", got, want)
	}
}

func TestAgent_RegisterTools_permanentErrorsAreNotRetried(t *testing.T) {
	refused := &runtimesocket.Error{Class: evaluator.ReasonProxyError, Code: runtimesocket.InvalidRequest}
	badToken := &runtimesocket.Error{Class: evaluator.ReasonProxyError, Code: "invalid_runtime_token"}
	busy := &runtimesocket.Error{Class: evaluator.ReasonProxyError, Code: "agent_config_unavailable"}
	noCode := &runtimesocket.Error{Class: evaluator.ReasonProxyError}
	unavailable := &runtimesocket.Error{Class: evaluator.ReasonProxyUnavailable}
	tests := []struct {
		name         string
		errs         []error
		badSpec      bool
		wantRejected bool
		wantSends    int
	}{
		{name: "kei-proxy refuses with a code", errs: []error{refused}, wantRejected: true, wantSends: 1},
		{name: "invalid manifest", errs: []error{fmt.Errorf("send: %w", toolsync.ErrInvalidManifest)}, wantRejected: true, wantSends: 1},
		{name: "missing token", errs: []error{&runtimesocket.Error{Class: evaluator.ReasonMissingToken}}, wantRejected: true, wantSends: 1},
		{name: "manifest that does not encode is never sent", badSpec: true, wantRejected: true, wantSends: 0},
		{name: "invalid runtime token", errs: []error{badToken}, wantRejected: true, wantSends: 1},
		{name: "proxy error with a transient code is retried", errs: []error{busy, busy}, wantSends: 3},
		{name: "proxy error without a code is retried", errs: []error{noCode}, wantSends: 2},
		{name: "unreachable kei-proxy is retried", errs: []error{unavailable, unavailable}, wantSends: 3},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tool := newSpecTool("info_lookup")
			if tt.badSpec {
				// A connector route without a plan is invalid in manifest v4.
				tool.spec.Route = &toolspec.Route{ConnectorBinding: &toolspec.ConnectorBinding{AgentID: "a", ConnectorID: "c"}}
			}
			reg := &fakeRegistrar{errs: tt.errs}
			agent, err := New(Config{
				Backend: &scriptedBackend{}, KeiClient: allowClient(),
				Tools:                  []tools.Tool{tool},
				ToolRegistrar:          reg,
				ToolRegisterMinBackoff: time.Millisecond,
				ToolRegisterMaxBackoff: time.Millisecond,
			})
			if err != nil {
				t.Fatalf("New() error = %v", err)
			}
			err = agent.RegisterTools(context.Background())
			if got := errors.Is(err, ErrToolsRejected); got != tt.wantRejected {
				t.Fatalf("RegisterTools() error = %v, rejected %v, want %v", err, got, tt.wantRejected)
			}
			if len(reg.sent) != tt.wantSends {
				t.Fatalf("registrar sends = %d, want %d", len(reg.sent), tt.wantSends)
			}
		})
	}
}

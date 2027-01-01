package research_test

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Soypete/twitch-llm-bot/internal/pedro"
	"github.com/Soypete/twitch-llm-bot/internal/pedro/research"
	"github.com/Soypete/twitch-llm-bot/metrics"
	"github.com/haikeilabs/agentware/go/kei/evaluator"
	"github.com/haikeilabs/agentware/go/llm"
	"github.com/haikeilabs/agentware/go/tools"
	"github.com/prometheus/client_golang/prometheus"
)

// sourceTool is a governed tool that answers after delay.
type sourceTool struct {
	name   string
	delay  time.Duration
	output string // empty: the tool fails
	runs   atomic.Int32
}

func (s *sourceTool) Name() string        { return s.name }
func (s *sourceTool) Description() string { return "source" }
func (s *sourceTool) KeiScope() tools.KeiScope {
	return tools.KeiScope{Service: "test", Source: "test", OperationClass: "read"}
}
func (s *sourceTool) Execute(ctx context.Context, _ map[string]any) (*tools.Result, error) {
	s.runs.Add(1)
	select {
	case <-time.After(s.delay):
	case <-ctx.Done():
		return &tools.Result{Error: "interrupted"}, nil
	}
	if s.output == "" {
		return &tools.Result{Error: "secret detail"}, nil
	}
	return &tools.Result{Success: true, Output: s.output}, nil
}

// researchTool offers a Coordinator to the agent and keeps what it returned.
type researchTool struct {
	*research.Coordinator
	mu     sync.Mutex
	result *tools.Result
	err    error
	took   time.Duration
}

func (r *researchTool) Name() string        { return "research" }
func (r *researchTool) Description() string { return "research" }
func (r *researchTool) KeiScope() tools.KeiScope {
	return tools.KeiScope{Service: "test", Source: "test", OperationClass: "read"}
}
func (r *researchTool) Execute(ctx context.Context, args map[string]any) (*tools.Result, error) {
	start := time.Now()
	result, err := r.Coordinator.Execute(ctx, args)
	r.mu.Lock()
	defer r.mu.Unlock()
	r.result, r.err, r.took = result, err, time.Since(start)
	return result, err
}

// kei denies the tool named deny and takes forever to answer for hang. It
// ignores ctx, as the SDK's evaluator makes the real client do.
type kei struct {
	deny, hang string
	release    chan struct{}
}

func (k kei) Authorize(_ context.Context, req evaluator.AuthorizeRequest) (map[string]any, error) {
	if req.Tool == k.hang {
		<-k.release
	}
	if req.Tool == k.deny {
		return map[string]any{"decision": "deny", "reason": "no permit"}, nil
	}
	return map[string]any{"decision": "allow"}, nil
}

// model is a server with two slots. A chat request with a tool result gets a
// reply, other chat requests the research call, and requests without tools
// (summaries) a summary after summaryTime.
type model struct {
	slots       chan struct{}
	call        map[string]any
	summaryTime time.Duration
	summary     string
	summaryErr  error

	summaries, active, peak atomic.Int32
	chatWait                atomic.Int64 // longest wait of a chat request for a slot
}

func newModel(call map[string]any) *model {
	return &model{slots: make(chan struct{}, 2), call: call}
}

func (m *model) SupportsNativeToolCalling() bool { return true }
func (m *model) ModelName() string               { return "test-model" }
func (m *model) ContextWindowSize() int          { return 0 }
func (m *model) Complete(ctx context.Context, req *llm.Request) (*llm.Response, error) {
	start := time.Now()
	m.slots <- struct{}{}
	defer func() { <-m.slots }()
	if len(req.Tools) == 0 {
		m.summaries.Add(1)
		m.peak.Store(max(m.peak.Load(), m.active.Add(1)))
		defer m.active.Add(-1)
		select {
		case <-time.After(m.summaryTime):
			return &llm.Response{Content: m.summary}, m.summaryErr
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	m.chatWait.Store(max(m.chatWait.Load(), int64(time.Since(start))))
	if req.Messages[len(req.Messages)-1].Role == llm.RoleTool {
		return &llm.Response{Content: "reply"}, nil
	}
	return &llm.Response{ToolCalls: []llm.ToolCall{{ID: "1", Name: "research", Args: m.call}}}, nil
}

// source reads the argument named after it.
func source(name string) research.Source {
	return research.Source{Name: name, Tool: name + "_tool", Args: func(args map[string]any) (map[string]any, bool) {
		v, ok := args[name]
		return map[string]any{"query": v}, ok
	}}
}

// newAgent builds a real agent, with the real Kei evaluator, that offers
// research over the sources a, b and c.
func newAgent(t *testing.T, m *model, client evaluator.Client, limiter *research.ModelLimiter, sources ...*sourceTool) (*pedro.Agent, *researchTool) {
	t.Helper()
	logger := slog.New(slog.DiscardHandler)
	c, err := research.New(research.Config{
		ToolName: "research", Sources: []research.Source{source("a"), source("b"), source("c")}, Limiter: limiter, Logger: logger,
	})
	if err != nil {
		t.Fatal(err)
	}
	rt := &researchTool{Coordinator: c}
	offered := []tools.Tool{rt}
	for _, s := range sources {
		offered = append(offered, s)
	}
	agent, err := pedro.New(pedro.Config{Backend: m, KeiClient: client, Tools: offered, Logger: logger})
	if err != nil {
		t.Fatal(err)
	}
	return agent, rt
}

// counted is the value of the results counter for one source and outcome.
func counted(t *testing.T, source, outcome string) float64 {
	t.Helper()
	reg := prometheus.NewRegistry()
	reg.MustRegister(metrics.ResearchSourceCallsTotal.WithLabelValues(source, outcome))
	families, err := reg.Gather()
	if err != nil {
		t.Fatal(err)
	}
	return families[0].GetMetric()[0].GetCounter().GetValue()
}

type found struct {
	Findings []struct {
		Source  string `json:"source"`
		Result  string `json:"result"`
		Summary string `json:"summary"`
	} `json:"findings"`
	Unavailable []string `json:"unavailable"`
	Note        string   `json:"note"`
}

func parse(t *testing.T, r *tools.Result) (answered []string, out found) {
	t.Helper()
	if err := json.Unmarshal([]byte(r.Output), &out); err != nil {
		t.Fatalf("output %q: %v", r.Output, err)
	}
	for _, f := range out.Findings {
		answered = append(answered, f.Source)
	}
	return answered, out
}

var all = map[string]any{"a": "1", "b": "2", "c": "3"}

func TestCoordinator_partialResults(t *testing.T) {
	ok := func(name string, delay time.Duration) *sourceTool {
		return &sourceTool{name: name + "_tool", delay: delay, output: `{"from":"` + name + `"}`}
	}
	tests := []struct {
		name        string
		args        map[string]any
		sources     []*sourceTool
		kei         kei
		answered    []string
		unavailable []string
		failed      bool
		outcome     string // of source b
		took        time.Duration
		notRun      string
	}{
		{name: "all succeed, at the same time", args: all, sources: []*sourceTool{ok("a", 2*time.Second), ok("b", 3*time.Second), ok("c", 1*time.Second)},
			answered: []string{"a", "b", "c"}, outcome: "ok", took: 3 * time.Second},
		{name: "only the sources named are asked", args: map[string]any{"a": "1", "b": "2"}, sources: []*sourceTool{ok("a", 0), ok("b", 0), ok("c", 0)},
			answered: []string{"a", "b"}, outcome: "ok", notRun: "c_tool"},
		{name: "one times out", args: all, sources: []*sourceTool{ok("a", 0), ok("b", time.Hour), ok("c", 0)},
			answered: []string{"a", "c"}, unavailable: []string{"b"}, outcome: "timeout", took: research.DefaultSourceTimeout},
		{name: "one is denied by kei", args: all, sources: []*sourceTool{ok("a", 0), ok("b", 0), ok("c", 0)}, kei: kei{deny: "b_tool"},
			answered: []string{"a", "c"}, unavailable: []string{"b"}, outcome: "denied", notRun: "b_tool"},
		{name: "kei hangs on one", args: all, sources: []*sourceTool{ok("a", 0), ok("b", 0), ok("c", 0)}, kei: kei{hang: "b_tool"},
			answered: []string{"a", "c"}, unavailable: []string{"b"}, outcome: "timeout", took: research.DefaultSourceTimeout},
		{name: "one fails", args: all, sources: []*sourceTool{ok("a", 0), {name: "b_tool"}, ok("c", 0)},
			answered: []string{"a", "c"}, unavailable: []string{"b"}, outcome: "failed"},
		{name: "none answers", args: map[string]any{"b": "2"}, sources: []*sourceTool{{name: "b_tool"}}, failed: true, outcome: "failed"},
		{name: "no source named", args: map[string]any{}, sources: []*sourceTool{ok("b", 0)}, failed: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				tt.kei.release = make(chan struct{})
				defer close(tt.kei.release)
				before := map[string]float64{}
				for _, o := range []string{"ok", "denied", "timeout", "canceled", "failed"} {
					before[o] = counted(t, "b", o)
				}
				m := newModel(tt.args)
				agent, rt := newAgent(t, m, tt.kei, nil, tt.sources...)
				if reply, err := agent.Chat(t.Context(), pedro.ChatRequest{UserMessage: "hi"}); err != nil || reply != "reply" {
					t.Fatalf("Chat() = %q, %v", reply, err)
				}
				if rt.err != nil || rt.result.Success == tt.failed {
					t.Fatalf("Execute() = %+v, %v, want failed %v", rt.result, rt.err, tt.failed)
				}
				if rt.took != tt.took {
					t.Errorf("took %v, want %v", rt.took, tt.took)
				}
				for o, n := range before {
					want := 0.0
					if o == tt.outcome {
						want = 1
					}
					if got := counted(t, "b", o) - n; got != want {
						t.Errorf("outcome %q of b counted %v times, want %v", o, got, want)
					}
				}
				for _, s := range tt.sources {
					if s.name == tt.notRun && s.runs.Load() != 0 {
						t.Errorf("%s ran", s.name)
					}
				}
				if m.summaries.Load() != 0 {
					t.Error("a subagent called the model without a limiter")
				}
				if tt.failed {
					return
				}
				answered, out := parse(t, rt.result)
				if !slices.Equal(answered, tt.answered) || !slices.Equal(out.Unavailable, tt.unavailable) {
					t.Errorf("answered %v, unavailable %v, want %v, %v", answered, out.Unavailable, tt.answered, tt.unavailable)
				}
				if (out.Note != "") != (len(tt.unavailable) > 0) {
					t.Errorf("note = %q with unavailable %v", out.Note, out.Unavailable)
				}
				if got := out.Findings[0].Result; got != tt.sources[0].output {
					t.Errorf("result = %q, want the tool's output %q", got, tt.sources[0].output)
				}
				if strings.Contains(rt.result.Output, "secret") || strings.Contains(rt.result.Output, "permit") {
					t.Errorf("the model got a failure's detail: %s", rt.result.Output)
				}
			})
		})
	}
}

// Cancelling the chat turn stops every source, even one kei-proxy holds up.
func TestCoordinator_turnCanceled(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		defer close(release)
		slow := &sourceTool{name: "a_tool", delay: time.Hour, output: "{}"}
		stuck := &sourceTool{name: "b_tool", output: "{}"}
		agent, rt := newAgent(t, newModel(map[string]any{"a": "1", "b": "2"}), kei{hang: "b_tool", release: release}, nil, slow, stuck)
		canceled := counted(t, "a", "canceled")

		ctx, cancel := context.WithCancel(t.Context())
		time.AfterFunc(2*time.Second, cancel)
		_, err := agent.Chat(ctx, pedro.ChatRequest{UserMessage: "hi"})
		if !errors.Is(err, context.Canceled) || !errors.Is(rt.err, context.Canceled) {
			t.Fatalf("Chat() = %v, Execute() = %v, want context.Canceled", err, rt.err)
		}
		if rt.took != 2*time.Second {
			t.Errorf("Execute() took %v after a cancel at 2s", rt.took)
		}
		if got := counted(t, "a", "canceled") - canceled; got != 1 {
			t.Errorf("canceled counted %v times, want 1", got)
		}
	})
}

// Many research calls summarize at once; a chat reply must still find a free
// model slot every time.
func TestCoordinator_keepsAChatSlotFree(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		limiter, err := research.NewModelLimiter(2, 1)
		if err != nil {
			t.Fatal(err)
		}
		long := `{"text":"` + strings.Repeat("x", 2000) + `"}`
		m := newModel(all)
		m.summary, m.summaryTime = "short", 2*time.Second
		agent, _ := newAgent(t, m, kei{}, limiter,
			&sourceTool{name: "a_tool", output: long}, &sourceTool{name: "b_tool", output: long}, &sourceTool{name: "c_tool", output: long})

		// Turns start 3s apart, so each one's first request meets the
		// summaries of the turns before it.
		var wg sync.WaitGroup
		for i := range 5 {
			wg.Go(func() {
				time.Sleep(time.Duration(i) * 3 * time.Second)
				if _, err := agent.Chat(t.Context(), pedro.ChatRequest{UserMessage: "hi"}); err != nil {
					t.Errorf("Chat() error = %v", err)
				}
			})
		}
		wg.Wait()
		if m.summaries.Load() < 5 {
			t.Fatalf("only %d summaries: no load", m.summaries.Load())
		}
		if got := m.peak.Load(); got != 1 {
			t.Errorf("%d summaries ran at once, want 1", got)
		}
		if got := time.Duration(m.chatWait.Load()); got != 0 {
			t.Errorf("a chat request waited %v for a model slot", got)
		}
	})
}

func TestCoordinator_summaries(t *testing.T) {
	long := `{"text":"` + strings.Repeat("x", 2000) + `"}`
	tests := []struct {
		name    string
		output  string
		summary string
		time    time.Duration
		err     error
		want    string // the finding, when it is a summary
		calls   int32
	}{
		{name: "long result", output: long, summary: "thinking</think> the facts ", want: "the facts", calls: 1},
		{name: "summary is capped", output: long, summary: strings.Repeat("y", 900), want: strings.Repeat("y", 800), calls: 1},
		{name: "short result", output: `{"text":"x"}`},
		{name: "model error keeps the result", output: long, err: errors.New("down"), calls: 1},
		{name: "empty summary keeps the result", output: long, calls: 1},
		{name: "slow model keeps the result", output: long, summary: "late", time: time.Hour, calls: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				limiter, err := research.NewModelLimiter(0, 0)
				if err != nil {
					t.Fatal(err)
				}
				m := newModel(map[string]any{"a": "1"})
				m.summary, m.summaryTime, m.summaryErr = tt.summary, tt.time, tt.err
				agent, rt := newAgent(t, m, kei{}, limiter, &sourceTool{name: "a_tool", output: tt.output})
				if _, err := agent.Chat(t.Context(), pedro.ChatRequest{UserMessage: "hi"}); err != nil {
					t.Fatal(err)
				}
				if rt.took > research.DefaultCallTimeout {
					t.Errorf("took %v, over the limit", rt.took)
				}
				if got := m.summaries.Load(); got != tt.calls {
					t.Errorf("%d model calls, want %d", got, tt.calls)
				}
				_, out := parse(t, rt.result)
				result := tt.output
				if tt.want != "" {
					result = ""
				}
				if got := out.Findings[0]; got.Summary != tt.want || got.Result != result {
					t.Errorf("finding = %+v, want summary %q, result %q", got, tt.want, result)
				}
			})
		})
	}
}

func TestCoordinator_needsTheAgent(t *testing.T) {
	c, err := research.New(research.Config{ToolName: "research", Sources: []research.Source{source("a")}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Execute(context.Background(), map[string]any{"a": "1"}); err == nil {
		t.Error("Execute() outside the agent: error = nil")
	}
}

func TestNew_rejects(t *testing.T) {
	a := source("a")
	for name, sources := range map[string][]research.Source{
		"none": nil, "duplicate": {a, a}, "no name": {{Tool: "t", Args: a.Args}}, "no tool": {{Name: "a", Args: a.Args}}, "no args": {{Name: "a", Tool: "t"}}, "itself": {{Name: "a", Tool: "research", Args: a.Args}},
	} {
		if _, err := research.New(research.Config{ToolName: "research", Sources: sources}); err == nil {
			t.Errorf("%s: error = nil", name)
		}
	}
	if _, err := research.New(research.Config{Sources: []research.Source{a}}); err == nil {
		t.Error("no tool name: error = nil")
	}
}

func TestNewModelLimiter(t *testing.T) {
	tests := []struct {
		total, reserved int
		wantErr         bool
	}{
		{0, 0, false}, {2, 1, false}, {4, 3, false}, {1, 0, true}, {2, 2, true}, {2, -1, true}, {-1, 1, true},
	}
	for _, tt := range tests {
		if _, err := research.NewModelLimiter(tt.total, tt.reserved); (err != nil) != tt.wantErr {
			t.Errorf("NewModelLimiter(%d, %d) error = %v, wantErr %v", tt.total, tt.reserved, err, tt.wantErr)
		}
	}
}

func TestModelLimiter_Do_contextDone(t *testing.T) {
	l, err := research.NewModelLimiter(2, 1)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	for range 20 { // select picks at random when both are ready
		if err := l.Do(ctx, func(context.Context) error { t.Error("fn ran"); return nil }); !errors.Is(err, context.Canceled) {
			t.Fatalf("Do() = %v, want context.Canceled", err)
		}
	}
}

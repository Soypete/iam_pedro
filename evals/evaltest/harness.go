// Package evaltest runs Pedro's Twitch chat client offline. Everything from
// twitchchat.Client down to the tools is the production code; only the ends
// are fakes: the model server, the kei-proxy socket, and the web and history
// backends.
//
// It must never import the twitch package: twitch's own tests import it, and
// Go rejects that cycle. Callers pass the channel in Options instead.
package evaltest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/Soypete/twitch-llm-bot/ai/twitchchat"
	"github.com/Soypete/twitch-llm-bot/evals"
	"github.com/Soypete/twitch-llm-bot/internal/history"
	"github.com/Soypete/twitch-llm-bot/internal/pedro"
	pedrotools "github.com/Soypete/twitch-llm-bot/internal/pedro/tools"
	"github.com/Soypete/twitch-llm-bot/logging"
	"github.com/haikeilabs/agentware/go/kei/evaluator"
	"github.com/haikeilabs/agentware/go/kei/runtimesocket"
	aw "github.com/haikeilabs/agentware/go/tools"
)

// Options configures a Harness.
type Options struct {
	// Root is the path of the repository root.
	Root string
	// Channel is the Twitch channel Pedro serves.
	Channel string
	// PermittedTools are the tools Kei permits. Nil permits all of Pedro's.
	PermittedTools []string
	// Backends is what the tools find.
	Backends Backends
}

// Backends is the data behind the web and history tools.
type Backends struct {
	Web     pedro.SearchPayload
	Live    []history.Message
	Archive []history.Summary
}

// Harness is Pedro's chat client wired to fakes.
type Harness struct {
	// Client is the production client; hand it to code that needs an
	// ai.Chatter.
	Client *twitchchat.Client

	model    *scriptedModel
	proxy    *keiProxy
	executed *recorder
}

// New starts the fakes, builds the client against them, and registers the
// tools with the fake kei-proxy. It sets environment variables, so the test
// must not be parallel.
func New(t *testing.T, opts Options) *Harness {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the kei-proxy runtime socket is Unix only")
	}
	model := startModel(t)
	proxy := startKeiProxy(t, model.url, opts.PermittedTools)
	t.Setenv(runtimesocket.SocketPathEnv, proxy.path)
	t.Setenv(evaluator.RuntimeTokenEnv, runtimeToken)
	t.Setenv(runtimesocket.ServicePrincipalNameEnv, servicePrincipal)
	t.Setenv(runtimesocket.ServicePrincipalIDEnv, "")

	executed := &recorder{}
	tools, err := pedrotools.NewChatTools(pedrotools.DefaultChatPaths(opts.Root), pedrotools.ChatBackends{
		Searcher: opts.Backends,
		Embedder: fixedEmbedder{},
		Live:     liveStore{opts.Backends.Live, executed},
		Archive:  archiveStore{opts.Backends.Archive, executed},
	})
	if err != nil {
		t.Fatalf("build chat tools: %v", err)
	}
	for i, tool := range tools {
		spec, ok := tool.(chatTool)
		if !ok {
			t.Fatalf("tool %q is not a template tool", tool.Name())
		}
		tools[i] = recordedTool{chatTool: spec, rec: executed}
	}
	client, err := twitchchat.Setup(logging.NewLogger("error", io.Discard),
		pedro.WithTools(tools...), pedro.WithChannel(opts.Channel))
	if err != nil {
		t.Fatalf("set up the chat client: %v", err)
	}
	if err := client.RegisterTools(context.Background()); err != nil {
		t.Fatalf("register tools with the fake kei-proxy: %v", err)
	}
	return &Harness{Client: client, model: model, proxy: proxy, executed: executed}
}

// Turn is what one chat turn did, seen from outside the agent.
type Turn struct {
	// Prompt and Tools are the user message and tool definitions the model
	// received.
	Prompt string
	Tools  []evals.Tool
	// Calls are the tool calls, and Results what the model got back for each.
	Calls   []evals.Call
	Results []string
	// Channels are the channels history was searched in.
	Channels []string
}

// Load sets the model's script for the next turn.
func (h *Harness) Load(steps []Step) {
	h.model.load(steps)
	h.executed.reset()
	h.proxy.takeDecisions()
}

// Turn returns what happened since Load. It fails when the script was not
// used exactly, when a tool ran without a Kei permit for those arguments, or
// when the model saw anything but the generic text for a call that did not
// succeed.
func (h *Harness) Turn() (Turn, error) {
	requests, err := h.model.finish()
	if err != nil {
		return Turn{}, err
	}
	if len(requests) == 0 {
		return Turn{}, fmt.Errorf("the model was never called")
	}
	first, last := requests[0], requests[len(requests)-1]
	turn := Turn{
		Prompt: first.Messages[len(first.Messages)-1].Content,
		Tools:  first.Tools,
	}
	executed, channels := h.executed.snapshot()
	turn.Channels = channels
	decisions := h.proxy.takeDecisions()

	// The last request holds the whole turn: each call and its result.
	results := map[string]string{}
	for _, m := range last.Messages {
		if m.Role == "tool" {
			results[m.ToolCallID] = m.Content
		}
	}
	for _, m := range last.Messages {
		for _, tc := range m.ToolCalls {
			call := evals.Call{Name: tc.Function.Name}
			if err := json.Unmarshal([]byte(tc.Function.Arguments), &call.Args); err != nil {
				return Turn{}, fmt.Errorf("arguments of %q: %w", call.Name, err)
			}
			result, ok := results[tc.ID]
			if !ok {
				return Turn{}, fmt.Errorf("the model got no result for its call to %q", call.Name)
			}
			facts := callFacts{
				offered: slices.ContainsFunc(turn.Tools, func(t evals.Tool) bool { return t.Function.Name == call.Name }),
				failed:  isGenericFailure(result),
			}
			// The agent runs calls one by one, so the next decision and the
			// next execution belong to this call if they match it.
			if len(decisions) > 0 && decisions[0].tool == call.Name && decisions[0].argsDigest == evaluator.ToolArgsDigest(call.Args) {
				facts.decided, facts.permitted = true, decisions[0].allowed
				decisions = decisions[1:]
			}
			if len(executed) > 0 && executed[0].Name == call.Name && reflect.DeepEqual(executed[0].Args, call.Args) {
				facts.ran = true
				executed = executed[1:]
			}
			if call.Outcome, err = facts.outcome(); err != nil {
				return Turn{}, fmt.Errorf("call to %q: %w (result %q)", call.Name, err, result)
			}
			turn.Calls = append(turn.Calls, call)
			turn.Results = append(turn.Results, result)
		}
	}
	if len(executed) > 0 || len(decisions) > 0 {
		return Turn{}, fmt.Errorf("%d executions and %d kei decisions match no call of the model", len(executed), len(decisions))
	}
	return turn, nil
}

// callFacts is what the fakes saw of one tool call.
type callFacts struct {
	offered   bool // the tool is one of Pedro's
	decided   bool // kei-proxy answered for it
	permitted bool // and the answer was allow
	ran       bool // the tool was executed
	failed    bool // the model got the generic failure text
}

// outcome classifies the call. It is an error when the agent broke its own
// rules: a tool ran without a permit, or the model got something other than
// the generic failure for a tool that did not run.
func (f callFacts) outcome() (evals.Outcome, error) {
	switch {
	case f.ran && !f.permitted:
		return "", errors.New("it ran without a kei permit")
	case !f.ran && !f.failed:
		return "", errors.New("it did not run, and the model did not get the generic failure")
	case !f.failed:
		return evals.OutcomeAllowed, nil
	case f.decided && !f.permitted:
		return evals.OutcomeDenied, nil
	case !f.decided && !f.offered:
		return evals.OutcomeUnregistered, nil
	default:
		return evals.OutcomeFailed, nil
	}
}

// isGenericFailure reports whether result carries the agent's generic failure
// text and no detail.
func isGenericFailure(result string) bool {
	body := strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(result, "<tool_response>"), "</tool_response>"))
	var failure map[string]string
	return json.Unmarshal([]byte(body), &failure) == nil &&
		reflect.DeepEqual(failure, map[string]string{"error": "tool unavailable"})
}

// recorder notes which tools ran and which channels they searched.
type recorder struct {
	mu       sync.Mutex
	calls    []evals.Call
	channels []string
}

func (r *recorder) reset() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls, r.channels = nil, nil
}

func (r *recorder) snapshot() ([]evals.Call, []string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]evals.Call(nil), r.calls...), append([]string(nil), r.channels...)
}

func (r *recorder) searched(channel string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.channels = append(r.channels, channel)
}

// chatTool is what the agent needs from a template tool.
type chatTool interface {
	pedro.SpecTool
	InputSchema() map[string]any
}

// recordedTool records that the wrapped tool ran.
type recordedTool struct {
	chatTool
	rec *recorder
}

func (t recordedTool) Execute(ctx context.Context, args map[string]any) (*aw.Result, error) {
	t.rec.mu.Lock()
	t.rec.calls = append(t.rec.calls, evals.Call{Name: t.Name(), Args: args})
	t.rec.mu.Unlock()
	return t.chatTool.Execute(ctx, args)
}

// Search makes Backends the web searcher.
func (b Backends) Search(context.Context, string) (*pedro.SearchPayload, error) {
	return &b.Web, nil
}

type fixedEmbedder struct{}

func (fixedEmbedder) Embed(context.Context, string) ([]float32, error) {
	return make([]float32, history.EmbeddingDim), nil
}

type liveStore struct {
	messages []history.Message
	rec      *recorder
}

func (s liveStore) Search(_ context.Context, channel string, _ []float32, limit int) ([]history.Message, error) {
	s.rec.searched(channel)
	return s.messages[:min(limit, len(s.messages))], nil
}

type archiveStore struct {
	summaries []history.Summary
	rec       *recorder
}

func (s archiveStore) Search(_ context.Context, channel string, _ []float32, limit int) ([]history.Summary, error) {
	s.rec.searched(channel)
	return s.summaries[:min(limit, len(s.summaries))], nil
}

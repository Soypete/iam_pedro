package twitchchat

import (
	"context"
	"errors"
	"net/url"
	"strings"
	"testing"

	"github.com/Soypete/twitch-llm-bot/internal/pedro"
	"github.com/Soypete/twitch-llm-bot/logging"
	"github.com/Soypete/twitch-llm-bot/metrics"
	"github.com/Soypete/twitch-llm-bot/types"
	"github.com/google/uuid"
	"github.com/haikeilabs/agentware/go/kei/evaluator"
	"github.com/haikeilabs/agentware/go/llm"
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

// allowKeiClient is a stub Kei client that allows every tool call, so these
// tests never touch a real kei-proxy.
type allowKeiClient struct{}

func (allowKeiClient) Authorize(context.Context, evaluator.AuthorizeRequest) (map[string]any, error) {
	return map[string]any{"decision": "allow", "policy_id": "stub-allow"}, nil
}

type stubTool struct{}

func (stubTool) Name() string        { return "web_search" }
func (stubTool) Description() string { return "stub tool" }
func (stubTool) Execute(context.Context, map[string]any) (*tools.Result, error) {
	return &tools.Result{Success: true, Output: "ok"}, nil
}

func newTestClient(t *testing.T, backend llm.Backend) *Client {
	t.Helper()
	agent, err := pedro.New(pedro.Config{
		Backend:   backend,
		KeiClient: allowKeiClient{},
		Tools:     []tools.Tool{stubTool{}},
	})
	if err != nil {
		t.Fatalf("pedro.New() error = %v", err)
	}
	return &Client{
		agent:     agent,
		modelName: "test-model",
		logger:    logging.Default(),
	}
}

func expvarInt(t *testing.T, v interface{ Value() int64 }) int {
	t.Helper()
	return int(v.Value())
}

func TestSingleMessageResponse_plain(t *testing.T) {
	backend := &scriptedBackend{responses: []*llm.Response{{Content: "hello there soypet2HappyPedro"}}}
	client := newTestClient(t, backend)

	got, err := client.SingleMessageResponse(context.Background(), types.TwitchMessage{Username: "viewer", Text: "hi pedro"}, uuid.New())
	if err != nil {
		t.Fatalf("SingleMessageResponse() error = %v", err)
	}
	if got.Text != "hello there soypet2HappyPedro" {
		t.Errorf("Text = %q", got.Text)
	}
	// The exchange must land in the rolling history.
	if len(client.chatHistory) != 2 {
		t.Fatalf("chatHistory len = %d, want 2", len(client.chatHistory))
	}
	if client.chatHistory[0].Role != llm.RoleUser || !strings.Contains(client.chatHistory[0].Content, "viewer: hi pedro") {
		t.Errorf("chatHistory[0] = %+v", client.chatHistory[0])
	}
	if client.chatHistory[1].Role != llm.RoleAssistant || client.chatHistory[1].Content != "hello there soypet2HappyPedro" {
		t.Errorf("chatHistory[1] = %+v", client.chatHistory[1])
	}
}

func TestSingleMessageResponse_reasoningStripped(t *testing.T) {
	backend := &scriptedBackend{responses: []*llm.Response{{Content: "<thinking>let me think</thinking>\nhello there"}}}
	client := newTestClient(t, backend)

	got, err := client.SingleMessageResponse(context.Background(), types.TwitchMessage{Username: "viewer", Text: "hi"}, uuid.New())
	if err != nil {
		t.Fatalf("SingleMessageResponse() error = %v", err)
	}
	if got.Text != "hello there" {
		t.Errorf("Text = %q, want reasoning stripped and cleaned", got.Text)
	}
}

func TestSingleMessageResponse_reasoningParseFailure(t *testing.T) {
	before := expvarInt(t, metrics.TwitchChatTurnApologyCount)
	backend := &scriptedBackend{responses: []*llm.Response{{Content: "<thinking>never closed"}}}
	client := newTestClient(t, backend)

	got, err := client.SingleMessageResponse(context.Background(), types.TwitchMessage{Username: "viewer", Text: "hi"}, uuid.New())
	if err != nil {
		t.Fatalf("SingleMessageResponse() error = %v, want a short apology", err)
	}
	if !strings.Contains(got.Text, "sorry") {
		t.Errorf("Text = %q, want a short apology", got.Text)
	}
	if got := expvarInt(t, metrics.TwitchChatTurnApologyCount); got != before+1 {
		t.Errorf("TwitchChatTurnApologyCount = %d, want %d", got, before+1)
	}
}

func TestSingleMessageResponse_emptyResponseApologyCounted(t *testing.T) {
	before := expvarInt(t, metrics.TwitchChatTurnApologyCount)
	beforeEmpty := expvarInt(t, metrics.EmptyLLMResponseCount)
	backend := &scriptedBackend{responses: []*llm.Response{{Content: "   "}}}
	client := newTestClient(t, backend)

	got, err := client.SingleMessageResponse(context.Background(), types.TwitchMessage{Username: "viewer", Text: "hi"}, uuid.New())
	if err != nil {
		t.Fatalf("SingleMessageResponse() error = %v", err)
	}
	want := "sorry, I cannot respond to @viewer. Please try again"
	if got.Text != want {
		t.Errorf("Text = %q, want %q", got.Text, want)
	}
	if got := expvarInt(t, metrics.TwitchChatTurnApologyCount); got != before+1 {
		t.Errorf("TwitchChatTurnApologyCount = %d, want %d", got, before+1)
	}
	if got := expvarInt(t, metrics.EmptyLLMResponseCount); got != beforeEmpty+1 {
		t.Errorf("EmptyLLMResponseCount = %d, want %d", got, beforeEmpty+1)
	}
}

func TestSingleMessageResponse_shutdownCancelIsNotAFailure(t *testing.T) {
	beforeFailed := expvarInt(t, metrics.FailedLLMGenCount)
	beforeTurnFail := expvarInt(t, metrics.TwitchChatTurnApologyCount)
	backend := &scriptedBackend{responses: []*llm.Response{{Content: "hello"}}}
	client := newTestClient(t, backend)

	// An already-canceled context is a shutdown, not a failed turn: no
	// apology, no failure counters.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := client.SingleMessageResponse(ctx, types.TwitchMessage{Username: "viewer", Text: "hi"}, uuid.New())
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("SingleMessageResponse() error = %v, want context.Canceled", err)
	}
	if got := expvarInt(t, metrics.FailedLLMGenCount); got != beforeFailed {
		t.Errorf("FailedLLMGenCount = %d, want %d (a shutdown is not a failure)", got, beforeFailed)
	}
	if got := expvarInt(t, metrics.TwitchChatTurnApologyCount); got != beforeTurnFail {
		t.Errorf("TwitchChatTurnApologyCount = %d, want %d (no apology on shutdown)", got, beforeTurnFail)
	}
}

func TestSingleMessageResponse_iterationLimitApology(t *testing.T) {
	// The model keeps calling the tool and never answers: with Twitch's
	// MaxIterations 2 the turn ends in ErrIterationLimit and the viewer
	// gets a short apology, not silence.
	backend := &scriptedBackend{responses: []*llm.Response{
		{ToolCalls: []llm.ToolCall{{ID: "c1", Name: "web_search", Args: map[string]any{"query": "a"}}}},
		{ToolCalls: []llm.ToolCall{{ID: "c2", Name: "web_search", Args: map[string]any{"query": "b"}}}},
		{ToolCalls: []llm.ToolCall{{ID: "c3", Name: "web_search", Args: map[string]any{"query": "c"}}}},
	}}
	agent, err := pedro.New(pedro.Config{
		Backend:       backend,
		KeiClient:     allowKeiClient{},
		Tools:         []tools.Tool{stubTool{}},
		MaxIterations: 2,
	})
	if err != nil {
		t.Fatalf("pedro.New() error = %v", err)
	}
	client := &Client{agent: agent, modelName: "test-model", logger: logging.Default()}

	got, err := client.SingleMessageResponse(context.Background(), types.TwitchMessage{Username: "viewer", Text: "hi"}, uuid.New())
	if err != nil {
		t.Fatalf("SingleMessageResponse() error = %v, want a short apology", err)
	}
	if !strings.Contains(got.Text, "sorry") {
		t.Errorf("Text = %q, want a short apology", got.Text)
	}
}

func TestSingleMessageResponse_empty(t *testing.T) {
	backend := &scriptedBackend{responses: []*llm.Response{{Content: "   "}}}
	client := newTestClient(t, backend)

	got, err := client.SingleMessageResponse(context.Background(), types.TwitchMessage{Username: "viewer", Text: "hi"}, uuid.New())
	if err != nil {
		t.Fatalf("SingleMessageResponse() error = %v", err)
	}
	want := "sorry, I cannot respond to @viewer. Please try again"
	if got.Text != want {
		t.Errorf("Text = %q, want %q", got.Text, want)
	}
}

func TestSingleMessageResponse_truncatedTo500(t *testing.T) {
	long := strings.Repeat("a", 600)
	backend := &scriptedBackend{responses: []*llm.Response{{Content: long}}}
	client := newTestClient(t, backend)

	got, err := client.SingleMessageResponse(context.Background(), types.TwitchMessage{Username: "viewer", Text: "hi"}, uuid.New())
	if err != nil {
		t.Fatalf("SingleMessageResponse() error = %v", err)
	}
	if len(got.Text) != maxResponseChars {
		t.Errorf("Text length = %d, want %d", len(got.Text), maxResponseChars)
	}
}

func TestSingleMessageResponse_truncatedMultibyte(t *testing.T) {
	// 600 'é' runes (2 bytes each). Truncation is by rune, so the result is
	// 500 runes (1000 bytes), never a split multibyte character, and the
	// unconditional TrimSpace leaves no trailing space.
	long := strings.Repeat("é", 600)
	backend := &scriptedBackend{responses: []*llm.Response{{Content: long}}}
	client := newTestClient(t, backend)

	got, err := client.SingleMessageResponse(context.Background(), types.TwitchMessage{Username: "viewer", Text: "hi"}, uuid.New())
	if err != nil {
		t.Fatalf("SingleMessageResponse() error = %v", err)
	}
	if runes := len([]rune(got.Text)); runes != maxResponseChars {
		t.Errorf("Text runes = %d, want %d", runes, maxResponseChars)
	}
	if len(got.Text) != maxResponseChars*2 {
		t.Errorf("Text bytes = %d, want %d (2 bytes per 'é')", len(got.Text), maxResponseChars*2)
	}
	if strings.HasSuffix(got.Text, " ") {
		t.Errorf("Text = %q, want no trailing space", got.Text)
	}
}

func TestSingleMessageResponse_truncatedTrailingSpace(t *testing.T) {
	// The 500th rune is a space; the unconditional TrimSpace removes it.
	long := strings.Repeat("é", 499) + " " + strings.Repeat("a", 101)
	backend := &scriptedBackend{responses: []*llm.Response{{Content: long}}}
	client := newTestClient(t, backend)

	got, err := client.SingleMessageResponse(context.Background(), types.TwitchMessage{Username: "viewer", Text: "hi"}, uuid.New())
	if err != nil {
		t.Fatalf("SingleMessageResponse() error = %v", err)
	}
	want := strings.Repeat("é", 499)
	if got.Text != want {
		t.Errorf("Text = %d runes, want %d ('é' x499, no trailing space)", len([]rune(got.Text)), 499)
	}
}

func TestSingleMessageResponse_backendUnavailableApology(t *testing.T) {
	// A backend outage (a transport error) is an infrastructure failure:
	// it is counted as a failed LLM generation, but the viewer still
	// gets a short apology.
	beforeFail := expvarInt(t, metrics.FailedLLMGenCount)
	beforeTurn := expvarInt(t, metrics.TwitchChatTurnApologyCount)
	backend := &scriptedBackend{err: &url.Error{Op: "Post", URL: "http://llm/v1/chat/completions", Err: errors.New("connection refused")}}
	client := newTestClient(t, backend)

	got, err := client.SingleMessageResponse(context.Background(), types.TwitchMessage{Username: "viewer", Text: "hi"}, uuid.New())
	if err != nil {
		t.Fatalf("SingleMessageResponse() error = %v, want a short apology", err)
	}
	if !strings.Contains(got.Text, "sorry") {
		t.Errorf("Text = %q, want a short apology", got.Text)
	}
	if got := expvarInt(t, metrics.FailedLLMGenCount); got != beforeFail+1 {
		t.Errorf("FailedLLMGenCount = %d, want %d", got, beforeFail+1)
	}
	if got := expvarInt(t, metrics.TwitchChatTurnApologyCount); got != beforeTurn+1 {
		t.Errorf("TwitchChatTurnApologyCount = %d, want %d", got, beforeTurn+1)
	}
}

// legacyBackend is a backend without native tool calling, so content the
// formatter cannot parse is an error, not a final answer.
type legacyBackend struct {
	*scriptedBackend
}

func (legacyBackend) SupportsNativeToolCalling() bool { return false }

func TestSingleMessageResponse_malformedToolCallApology(t *testing.T) {
	// A malformed tool call is the model's fault (ErrModelOutput): the
	// viewer gets a short apology, counted as a turn failure, not as a
	// failed LLM generation.
	beforeFail := expvarInt(t, metrics.FailedLLMGenCount)
	beforeTurn := expvarInt(t, metrics.TwitchChatTurnApologyCount)
	backend := &legacyBackend{&scriptedBackend{responses: []*llm.Response{{
		Content: `[{"id":"1","name":"web_search","arguments":{not json`,
	}}}}
	client := newTestClient(t, backend)

	got, err := client.SingleMessageResponse(context.Background(), types.TwitchMessage{Username: "viewer", Text: "hi"}, uuid.New())
	if err != nil {
		t.Fatalf("SingleMessageResponse() error = %v, want a short apology", err)
	}
	if !strings.Contains(got.Text, "sorry") {
		t.Errorf("Text = %q, want a short apology", got.Text)
	}
	if got := expvarInt(t, metrics.FailedLLMGenCount); got != beforeFail {
		t.Errorf("FailedLLMGenCount = %d, want %d (unchanged)", got, beforeFail)
	}
	if got := expvarInt(t, metrics.TwitchChatTurnApologyCount); got != beforeTurn+1 {
		t.Errorf("TwitchChatTurnApologyCount = %d, want %d", got, beforeTurn+1)
	}
}

func TestAppendHistory_capsAtTen(t *testing.T) {
	client := &Client{logger: logging.Default()}

	for i := 0; i < 15; i++ {
		client.appendHistory(llm.Message{Role: llm.RoleUser, Content: strings.Repeat("m", i+1)})
	}
	if len(client.chatHistory) != maxHistoryMessages {
		t.Fatalf("chatHistory len = %d, want %d", len(client.chatHistory), maxHistoryMessages)
	}
	// The oldest messages must be the ones dropped.
	if client.chatHistory[0].Content != strings.Repeat("m", 6) {
		t.Errorf("chatHistory[0] = %q, want the 6th message", client.chatHistory[0].Content)
	}
	if client.chatHistory[9].Content != strings.Repeat("m", 15) {
		t.Errorf("chatHistory[9] = %q, want the 15th message", client.chatHistory[9].Content)
	}
}

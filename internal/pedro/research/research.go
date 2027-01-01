// Package research splits one viewer question across several of Pedro's
// sources at the same time. Each source is asked by its own subagent: a
// goroutine that calls one of the agent's tools through pedro.Delegation, so
// Kei authorizes and audits it like any other tool call.
//
// The chat model does the splitting: it fills in one argument per source it
// wants. Subagents call the model only when a ModelLimiter is configured, and
// then only to shorten long results.
package research

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/Soypete/twitch-llm-bot/internal/pedro"
	"github.com/Soypete/twitch-llm-bot/metrics"
	"github.com/haikeilabs/agentware/go/tools"
	"golang.org/x/sync/errgroup"
)

// Time limits. They leave most of pedro.DefaultTurnTimeout for the model's
// two calls of a chat turn.
const (
	// DefaultSourceTimeout bounds one source, its Kei authorization
	// included.
	DefaultSourceTimeout = 6 * time.Second
	// DefaultCallTimeout bounds a whole research call, summaries included.
	DefaultCallTimeout = 12 * time.Second
)

// Source is one place research can look. To add one (Discord, for example),
// give Pedro a governed tool for it and list a Source that calls it.
type Source struct {
	// Name identifies the source to the model and in metrics.
	Name string
	// Tool is the name of the agent's tool that reads the source.
	Tool string
	// Args picks this source's tool arguments out of the research call's.
	// False means the call does not ask this source.
	Args func(args map[string]any) (map[string]any, bool)
}

// Config configures a Coordinator.
type Config struct {
	// ToolName is the name the agent offers the Coordinator under. No source
	// may use it: research would call itself. Required.
	ToolName string
	// Sources are the places research can look. Required.
	Sources []Source
	// SourceTimeout and CallTimeout are the time limits. Zero means
	// DefaultSourceTimeout and DefaultCallTimeout.
	SourceTimeout time.Duration
	CallTimeout   time.Duration
	// Limiter turns summaries of long results on and limits their model
	// calls. Nil means subagents never call the model.
	Limiter *ModelLimiter
	// Logger defaults to slog.Default().
	Logger *slog.Logger
}

// Coordinator runs research calls. It is safe for concurrent use.
type Coordinator struct {
	sources       []Source
	sourceTimeout time.Duration
	callTimeout   time.Duration
	limiter       *ModelLimiter
	logger        *slog.Logger
}

// New builds a Coordinator.
func New(cfg Config) (*Coordinator, error) {
	if cfg.ToolName == "" {
		return nil, errors.New("research: no tool name")
	}
	if len(cfg.Sources) == 0 {
		return nil, errors.New("research: no sources")
	}
	seen := map[string]bool{}
	for _, s := range cfg.Sources {
		if s.Name == "" || s.Tool == "" || s.Args == nil || seen[s.Name] {
			return nil, fmt.Errorf("research: source %q needs a unique name, a tool and an Args func", s.Name)
		}
		if s.Tool == cfg.ToolName {
			return nil, fmt.Errorf("research: source %q uses %s, the research tool itself", s.Name, s.Tool)
		}
		seen[s.Name] = true
	}
	c := &Coordinator{
		sources:       cfg.Sources,
		sourceTimeout: cfg.SourceTimeout,
		callTimeout:   cfg.CallTimeout,
		limiter:       cfg.Limiter,
		logger:        cfg.Logger,
	}
	if c.sourceTimeout <= 0 {
		c.sourceTimeout = DefaultSourceTimeout
	}
	if c.callTimeout <= 0 {
		c.callTimeout = DefaultCallTimeout
	}
	if c.logger == nil {
		c.logger = slog.Default()
	}
	return c, nil
}

// outcome is how one source ended, as the metrics label it.
type outcome string

const (
	outcomeOK       outcome = "ok"
	outcomeDenied   outcome = "denied"
	outcomeTimeout  outcome = "timeout"
	outcomeCanceled outcome = "canceled"
	outcomeFailed   outcome = "failed"
)

// unavailableNote tells the model what to do about unavailable sources.
const unavailableNote = "the unavailable sources could not be checked; tell the viewer that and do not guess what they say"

// finding is what one source answered: its tool's output as it came, or a
// summary of it. Exactly one of the two is set.
type finding struct {
	Source  string `json:"source"`
	Result  string `json:"result,omitempty"`
	Summary string `json:"summary,omitempty"`
}

// report is the research result the model gets. Unavailable names the
// sources that gave nothing. It does not say why: like any failed tool call,
// the reason stays in the logs, audit records and metrics.
type report struct {
	Findings    []finding `json:"findings"`
	Unavailable []string  `json:"unavailable,omitempty"`
	// Note is set when a source is unavailable.
	Note string `json:"note,omitempty"`
}

// Execute asks every source args names and returns what they found. Sources
// that fail, time out or are denied are listed as unavailable; the call
// itself fails only when no source answered. When ctx ends, Execute returns
// its error at once.
func (c *Coordinator) Execute(ctx context.Context, args map[string]any) (*tools.Result, error) {
	delegation, ok := pedro.DelegationFromContext(ctx)
	if !ok {
		return nil, errors.New("research: not called by the agent, so there is no governed tool client")
	}
	type ask struct {
		source Source
		args   map[string]any
	}
	var asks []ask
	for _, s := range c.sources {
		if a, ok := s.Args(args); ok {
			asks = append(asks, ask{s, a})
		}
	}
	if len(asks) == 0 {
		return &tools.Result{Error: "the call names no source"}, nil
	}
	metrics.ResearchFanoutSources.Observe(float64(len(asks)))

	runCtx, cancel := context.WithTimeout(ctx, c.callTimeout)
	defer cancel()
	// No errgroup.WithContext: one source failing must not stop the others.
	// The only error is the end of the chat turn, which stops them all.
	var group errgroup.Group
	results := make([]*finding, len(asks)) // nil: unavailable
	for i, a := range asks {
		group.Go(func() error {
			results[i] = c.run(runCtx, delegation, a.source, a.args)
			return ctx.Err()
		})
	}
	if err := group.Wait(); err != nil {
		return nil, fmt.Errorf("research: the chat turn ended: %w", err)
	}

	var out report
	for i, a := range asks {
		if results[i] == nil {
			out.Unavailable = append(out.Unavailable, a.source.Name)
			continue
		}
		out.Findings = append(out.Findings, *results[i])
	}
	if len(out.Unavailable) > 0 {
		out.Note = unavailableNote
	}
	if len(out.Findings) == 0 {
		return &tools.Result{Error: fmt.Sprintf("no source answered: %v", out.Unavailable)}, nil
	}
	data, err := json.Marshal(out)
	if err != nil {
		return nil, fmt.Errorf("research: encode the result: %w", err)
	}
	return &tools.Result{Success: true, Output: string(data)}, nil
}

// run is one subagent: it asks source and, when summaries are on, shortens a
// long answer. It returns nil when the source gave nothing.
func (c *Coordinator) run(ctx context.Context, delegation pedro.Delegation, source Source, args map[string]any) *finding {
	start := time.Now()
	output, err := c.call(ctx, delegation, source, args)
	result := classify(err)
	metrics.ResearchSourceDuration.WithLabelValues(source.Name).Observe(time.Since(start).Seconds())
	metrics.ResearchSourceCallsTotal.WithLabelValues(source.Name, string(result)).Inc()
	if err != nil {
		c.logger.Warn("research: source unavailable", "source", source.Name, "tool", source.Tool, "outcome", string(result), "error", err.Error())
		return nil
	}
	if c.limiter != nil && worthSummarizing(output) {
		summary, err := c.summarize(ctx, delegation, args, output)
		if err == nil {
			return &finding{Source: source.Name, Summary: summary}
		}
		c.logger.Warn("research: no summary, using the full result", "source", source.Name, "error", err.Error())
	}
	return &finding{Source: source.Name, Result: output}
}

// call runs the source's tool and returns no later than its time limit, even
// if the tool does not: the Kei evaluator ignores ctx while it waits for
// kei-proxy. A call left behind ends by itself after at most the Kei timeout,
// and then finds its context done.
func (c *Coordinator) call(ctx context.Context, delegation pedro.Delegation, source Source, args map[string]any) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, c.sourceTimeout)
	defer cancel()
	type answer struct {
		output string
		err    error
	}
	done := make(chan answer, 1)
	go func() {
		output, err := delegation.CallTool(ctx, source.Tool, args)
		done <- answer{output, err}
	}()
	select {
	case a := <-done:
		// A tool reports an interrupted request as its own failure.
		if errors.Is(a.err, pedro.ErrToolFailed) && ctx.Err() != nil {
			return "", fmt.Errorf("%w: %w", ctx.Err(), a.err)
		}
		return a.output, a.err
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

func classify(err error) outcome {
	switch {
	case err == nil:
		return outcomeOK
	case errors.Is(err, pedro.ErrToolDenied):
		return outcomeDenied
	case errors.Is(err, context.DeadlineExceeded):
		return outcomeTimeout
	case errors.Is(err, context.Canceled):
		return outcomeCanceled
	default:
		return outcomeFailed
	}
}

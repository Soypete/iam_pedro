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
	// DefaultDeadline bounds a whole research call, summaries included.
	DefaultDeadline = 12 * time.Second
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
	// Sources are the places research can look. Required.
	Sources []Source
	// SourceTimeout and Deadline are the time limits. Zero means
	// DefaultSourceTimeout and DefaultDeadline.
	SourceTimeout time.Duration
	Deadline      time.Duration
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
	deadline      time.Duration
	limiter       *ModelLimiter
	logger        *slog.Logger
}

// New builds a Coordinator.
func New(cfg Config) (*Coordinator, error) {
	if len(cfg.Sources) == 0 {
		return nil, errors.New("research: no sources")
	}
	seen := map[string]bool{}
	for _, s := range cfg.Sources {
		if s.Name == "" || s.Tool == "" || s.Args == nil || seen[s.Name] {
			return nil, fmt.Errorf("research: source %q needs a unique name, a tool and an Args func", s.Name)
		}
		seen[s.Name] = true
	}
	c := &Coordinator{
		sources:       cfg.Sources,
		sourceTimeout: cfg.SourceTimeout,
		deadline:      cfg.Deadline,
		limiter:       cfg.Limiter,
		logger:        cfg.Logger,
	}
	if c.sourceTimeout <= 0 {
		c.sourceTimeout = DefaultSourceTimeout
	}
	if c.deadline <= 0 {
		c.deadline = DefaultDeadline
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

// finding is what one source answered.
type finding struct {
	Source string `json:"source"`
	// Result is the source tool's JSON output, or a text summary of it.
	Result json.RawMessage `json:"result"`
}

// report is the research result the model gets. Unavailable names the
// sources that gave nothing. It does not say why: like any failed tool call,
// the reason stays in the logs, audit records and metrics.
type report struct {
	Findings    []finding `json:"findings"`
	Unavailable []string  `json:"unavailable,omitempty"`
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
	metrics.ResearchFanoutSize.Observe(float64(len(asks)))

	runCtx, cancel := context.WithTimeout(ctx, c.deadline)
	defer cancel()
	// No errgroup.WithContext: one source failing must not stop the others.
	// The only error is the end of the chat turn, which stops them all.
	var group errgroup.Group
	results := make([]json.RawMessage, len(asks)) // nil: unavailable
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
		out.Findings = append(out.Findings, finding{Source: a.source.Name, Result: results[i]})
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
func (c *Coordinator) run(ctx context.Context, delegation pedro.Delegation, source Source, args map[string]any) json.RawMessage {
	start := time.Now()
	output, err := c.call(ctx, delegation, source, args)
	result := classify(err)
	metrics.ResearchSourceDuration.WithLabelValues(source.Name).Observe(time.Since(start).Seconds())
	metrics.ResearchSourceResultsTotal.WithLabelValues(source.Name, string(result)).Inc()
	if err != nil {
		c.logger.Warn("research: source unavailable", "source", source.Name, "tool", source.Tool, "outcome", string(result), "error", err.Error())
		return nil
	}
	if c.limiter != nil && delegation.Model != nil && worthSummarizing(output) {
		summary, err := c.summarize(ctx, delegation.Model, args, output)
		if err == nil {
			return rawJSON(summary)
		}
		c.logger.Warn("research: no summary, using the full result", "source", source.Name, "error", err.Error())
	}
	if json.Valid([]byte(output)) {
		return json.RawMessage(output)
	}
	return rawJSON(output)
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

// rawJSON is s as a JSON string.
func rawJSON(s string) json.RawMessage {
	data, _ := json.Marshal(s) // a string always encodes
	return data
}

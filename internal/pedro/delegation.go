package pedro

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/haikeilabs/agentware/go/llm"
	"github.com/haikeilabs/agentware/go/middleware"
	"github.com/haikeilabs/agentware/go/tools"
)

var (
	// ErrToolDenied means policy stopped a delegated tool call: Kei denied
	// it or could not be asked. The tool did not run.
	ErrToolDenied = errors.New("pedro: delegated tool call denied")
	// ErrToolFailed means a delegated tool call was allowed but did not
	// succeed.
	ErrToolFailed = errors.New("pedro: delegated tool call failed")
)

// deniedPrefix starts the error text of a call the Agentware middleware
// denied. It is the only sign of a denial the middleware returns;
// TestDelegation_CallTool fails if an SDK update changes it.
const deniedPrefix = "denied by policy: "

// Delegation is what a tool may use to do its work through other tools. The
// agent puts one in the context of every tool call. Its tools are the
// agent's own audited client, so a delegated call is authorized by Kei and
// audited like a call the model makes.
type Delegation struct {
	// Tools runs the agent's tools behind Kei.
	Tools middleware.ToolExecutor
	// Model is the model of the current chat turn. Calls to it compete with
	// chat replies for the server's slots, so callers must limit them.
	Model llm.Backend
}

type delegationKey struct{}

// WithDelegation returns ctx carrying d. The agent calls it; tests of
// delegating tools may too.
func WithDelegation(ctx context.Context, d Delegation) context.Context {
	return context.WithValue(ctx, delegationKey{}, d)
}

// DelegationFromContext returns the Delegation of the current tool call, and
// false outside one.
func DelegationFromContext(ctx context.Context) (Delegation, bool) {
	d, ok := ctx.Value(delegationKey{}).(Delegation)
	return d, ok && d.Tools != nil
}

// CallTool runs the named tool as a subagent of the current caller: same Kei
// identity and metadata, its own run ID, one delegation level deeper. It
// returns the tool's output, or an error wrapping ErrToolDenied or
// ErrToolFailed. Error text is for logs, never for the model.
//
// The Kei evaluator authorizes without ctx, so CallTool can outlast ctx by
// up to the Kei timeout.
func (d Delegation) CallTool(ctx context.Context, name string, args map[string]any) (string, error) {
	caller, ok := middleware.CallerFromContext(ctx)
	if !ok {
		return "", fmt.Errorf("%w: %s: no caller in the context", ErrToolDenied, name)
	}
	result, err := d.Tools.Execute(middleware.WithCallerContext(ctx, caller.Delegate("")), name, args)
	switch {
	case err != nil:
		return "", fmt.Errorf("%w: %s: %w", ErrToolFailed, name, err)
	case result == nil:
		return "", fmt.Errorf("%w: %s: no result", ErrToolFailed, name)
	case result.Success:
		return result.Output, nil
	case strings.HasPrefix(result.Error, deniedPrefix):
		return "", fmt.Errorf("%w: %s: %s", ErrToolDenied, name, strings.TrimPrefix(result.Error, deniedPrefix))
	default:
		return "", fmt.Errorf("%w: %s: %s", ErrToolFailed, name, result.Error)
	}
}

// delegatingExecutor puts delegation in the context of every tool call.
type delegatingExecutor struct {
	inner      middleware.ToolExecutor
	delegation Delegation
}

func (e delegatingExecutor) Execute(ctx context.Context, toolName string, args map[string]any) (*tools.Result, error) {
	return e.inner.Execute(WithDelegation(ctx, e.delegation), toolName, args)
}

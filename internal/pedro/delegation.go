package pedro

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/haikeilabs/agentware/go/llm"
	"github.com/haikeilabs/agentware/go/middleware"
	"github.com/haikeilabs/agentware/go/reasoning"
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
// audited like a call the model makes. Only the agent can build a working
// one, so no other package can put an ungoverned client in its place; the zero
// value denies every call.
type Delegation struct {
	tools     middleware.ToolExecutor // the agent's tools behind Kei
	model     llm.Backend
	reasoning *reasoning.Adapter
}

// Model is the model of the current chat turn. Calls to it compete with chat
// replies for the server's slots, so callers must limit them. Pass its output
// through StripReasoning before using it.
func (d Delegation) Model() llm.Backend { return d.model }

// StripReasoning removes the reasoning from Model's output the way the agent
// does for chat replies. It fails when the reasoning cannot be told apart.
func (d Delegation) StripReasoning(output string) (string, error) {
	return d.reasoning.Strip(output)
}

type delegationKey struct{}

// withDelegation returns ctx carrying d. It is unexported so that only the
// agent decides what delegated calls go through.
func withDelegation(ctx context.Context, d Delegation) context.Context {
	return context.WithValue(ctx, delegationKey{}, d)
}

// DelegationFromContext returns the Delegation of the current tool call, and
// false outside one.
func DelegationFromContext(ctx context.Context) (Delegation, bool) {
	d, ok := ctx.Value(delegationKey{}).(Delegation)
	return d, ok && d.tools != nil
}

// CallTool runs the named tool as a subagent of the current caller: same Kei
// identity and metadata, its own run ID, one delegation level deeper. It
// returns the tool's output, or an error wrapping ErrToolDenied or
// ErrToolFailed. Error text is for logs, never for the model.
//
// The Kei evaluator authorizes without ctx, so CallTool can outlast ctx by
// up to the Kei timeout.
func (d Delegation) CallTool(ctx context.Context, name string, args map[string]any) (string, error) {
	if d.tools == nil {
		return "", fmt.Errorf("%w: %s: not inside a tool call of the agent", ErrToolDenied, name)
	}
	caller, ok := middleware.CallerFromContext(ctx)
	if !ok {
		return "", fmt.Errorf("%w: %s: no caller in the context", ErrToolDenied, name)
	}
	result, err := d.tools.Execute(middleware.WithCallerContext(ctx, caller.Delegate("")), name, args)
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
	return e.inner.Execute(withDelegation(ctx, e.delegation), toolName, args)
}

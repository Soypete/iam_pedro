package pedro

import (
	"context"
	"strings"

	"github.com/haikeilabs/agentware/go/middleware"
	"github.com/haikeilabs/agentware/go/tools"
)

// denyPrefix marks a policy denial in a tool result. The Kei detail after
// the prefix (reason, socket path, install command) must never reach the
// model, because the model could repeat it in public chat.
const denyPrefix = "denied by policy: "

// genericDenyExecutor wraps a middleware.ToolExecutor and replaces the
// policy-denial detail with a generic message before it is fed back to the
// model. The full Kei detail stays in the audit record and the logs, where
// it belongs.
type genericDenyExecutor struct {
	inner middleware.ToolExecutor
}

// Execute runs the tool through the wrapped executor and genericizes any
// policy denial.
func (g genericDenyExecutor) Execute(ctx context.Context, toolName string, args map[string]any) (*tools.Result, error) {
	result, err := g.inner.Execute(ctx, toolName, args)
	if err != nil {
		return result, err
	}
	if result != nil && !result.Success && strings.HasPrefix(result.Error, denyPrefix) {
		return &tools.Result{Success: false, Error: "tool unavailable"}, nil
	}
	return result, nil
}

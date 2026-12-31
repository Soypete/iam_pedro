package pedro

import (
	"context"
	"log/slog"

	"github.com/haikeilabs/agentware/go/middleware"
	"github.com/haikeilabs/agentware/go/tools"
)

// genericToolUnavailable is the only failure text the model ever sees for a
// failed tool result. The detail (Kei reason, socket path, tool error) must
// never reach the model, because the model could repeat it in public chat.
const genericToolUnavailable = "tool unavailable"

// genericFailExecutor wraps a middleware.ToolExecutor and replaces every
// failed tool result (deny, tool error, kei-proxy unreachable) with the
// same generic message before it is fed back to the model. The full detail
// stays in the audit record and the logs, where it belongs.
type genericFailExecutor struct {
	inner  middleware.ToolExecutor
	logger *slog.Logger
}

// Execute runs the tool through the wrapped executor and genericizes any
// failure.
func (g genericFailExecutor) Execute(ctx context.Context, toolName string, args map[string]any) (*tools.Result, error) {
	result, err := g.inner.Execute(ctx, toolName, args)
	if err != nil {
		g.logger.Warn("tool call failed, genericizing for the model", "tool", toolName, "error", err.Error())
		return &tools.Result{Success: false, Error: genericToolUnavailable}, nil
	}
	if result == nil {
		g.logger.Warn("tool call returned no result, genericizing for the model", "tool", toolName)
		return &tools.Result{Success: false, Error: genericToolUnavailable}, nil
	}
	if !result.Success {
		g.logger.Warn("tool call failed, genericizing for the model", "tool", toolName, "error", result.Error)
		return &tools.Result{Success: false, Error: genericToolUnavailable}, nil
	}
	return result, nil
}

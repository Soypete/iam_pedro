package pedro

import (
	"log/slog"

	"github.com/haikeilabs/agentware/go/middleware"
)

// slogAuditor records tool-call audit records to a slog logger and does not
// retain them, so production runs do not accumulate unbounded in-memory
// audit state. Kei keeps the authoritative audit trail; this is the
// local observability copy.
type slogAuditor struct {
	logger *slog.Logger
}

// Record logs one audit record.
func (a slogAuditor) Record(r middleware.AuditRecord) {
	a.logger.Info("tool call audited",
		"tool", r.ToolName,
		"decision", r.Decision,
		"policy", r.PolicyID,
		"success", r.Success,
		"latency_ms", r.LatencyMs,
		"error", r.Error,
	)
}

// Query is not supported; the slog auditor retains nothing.
func (a slogAuditor) Query(middleware.AuditFilter) []middleware.AuditRecord {
	return nil
}

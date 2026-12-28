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

// recordOnlyAuditor adapts a Record-only auditor to middleware.Auditor,
// which requires a Query that an auditor that retains nothing cannot
// support.
type recordOnlyAuditor struct {
	record func(middleware.AuditRecord)
}

func (r recordOnlyAuditor) Record(rec middleware.AuditRecord) { r.record(rec) }
func (recordOnlyAuditor) Query(middleware.AuditFilter) []middleware.AuditRecord {
	return nil
}

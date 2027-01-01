package tools

import (
	"encoding/json"
	"unicode/utf8"

	aw "github.com/haikeilabs/agentware/go/tools"
)

// runeBudget caps the text one tool call returns to the model. Every tool
// counts the same way: in runes, not bytes.
type runeBudget struct {
	left int
}

func newRuneBudget(runes int) *runeBudget {
	return &runeBudget{left: runes}
}

// take spends the runes of fields if they all fit in what is left, and
// reports whether they did. Nothing is spent when they do not fit.
func (b *runeBudget) take(fields ...string) bool {
	cost := 0
	for _, f := range fields {
		cost += utf8.RuneCountInString(f)
	}
	if cost > b.left {
		return false
	}
	b.left -= cost
	return true
}

// jsonResult is a successful tool result whose output is v as JSON.
func jsonResult(v any) *aw.Result {
	b, err := json.Marshal(v)
	if err != nil {
		return fail("encode tool result")
	}
	return &aw.Result{Success: true, Output: string(b)}
}

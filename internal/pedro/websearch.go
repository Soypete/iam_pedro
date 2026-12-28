package pedro

import (
	"context"
	"strings"

	"github.com/Soypete/twitch-llm-bot/metrics"
	"github.com/haikeilabs/agentware/go/tools"
)

// WebSearchToolName is the model-facing tool name for web search. OpenAI
// function names allow [a-zA-Z0-9_-] only, so the dot in the Kei name
// cannot be used here.
const WebSearchToolName = "web_search"

// WebSearchKeiName is the Kei-side name for the web search tool. It stays
// separate from the model-facing name; the KeiToolRegistration built from
// KeiScope maps the two.
const WebSearchKeiName = "web.search"

// DefaultWebSearchResultBytes caps how much search result payload is fed
// back to the model.
const DefaultWebSearchResultBytes = 4096

// Searcher performs a web search and returns the raw result payload.
// duckduckgo.Client satisfies this.
type Searcher interface {
	Search(query string) ([]byte, error)
}

// WebSearchTool searches the web for current information. It is read-only:
// it only queries the search API and returns the result to the model.
type WebSearchTool struct {
	Searcher       Searcher
	MaxResultBytes int
}

// NewWebSearchTool creates a WebSearchTool backed by searcher.
func NewWebSearchTool(searcher Searcher) *WebSearchTool {
	return &WebSearchTool{Searcher: searcher, MaxResultBytes: DefaultWebSearchResultBytes}
}

// Name returns the tool name.
func (t *WebSearchTool) Name() string {
	return WebSearchToolName
}

// Description returns the tool description shown to the model.
func (t *WebSearchTool) Description() string {
	return "Search the web for current information, news, or recent events"
}

// InputSchema returns the JSON schema for the tool arguments.
func (t *WebSearchTool) InputSchema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"query": map[string]any{
				"type":        "string",
				"description": "The search query to look up",
			},
		},
		"required":             []string{"query"},
		"additionalProperties": false,
	}
}

// KeiScope declares the tool as a read-only web operation for the Kei
// tool manifest.
func (t *WebSearchTool) KeiScope() tools.KeiScope {
	return tools.KeiScope{
		Source:         "web",
		OperationClass: "read",
		Service:        "web",
	}
}

// Execute runs the web search and returns the result payload, capped at
// MaxResultBytes. Failures are returned as unsuccessful results so the
// model can tell the user, not as hard errors.
func (t *WebSearchTool) Execute(_ context.Context, args map[string]any) (*tools.Result, error) {
	query, _ := args["query"].(string)
	query = strings.TrimSpace(query)
	if query == "" {
		return &tools.Result{Success: false, Error: "query is required"}, nil
	}
	if t.Searcher == nil {
		return &tools.Result{Success: false, Error: "no search backend configured"}, nil
	}

	raw, err := t.Searcher.Search(query)
	if err != nil {
		metrics.WebSearchFailCount.Add(1)
		return &tools.Result{Success: false, Error: "web search failed"}, nil
	}
	metrics.WebSearchSuccessCount.Add(1)

	if cap := t.MaxResultBytes; cap > 0 && len(raw) > cap {
		raw = raw[:cap]
	}
	return &tools.Result{Success: true, Output: string(raw)}, nil
}

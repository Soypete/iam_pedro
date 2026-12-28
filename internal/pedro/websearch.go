package pedro

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/Soypete/twitch-llm-bot/duckduckgo"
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

// DefaultWebSearchResultRunes caps how much search result text is fed back
// to the model, per extracted field.
const DefaultWebSearchResultRunes = 4096

// Searcher performs a web search and returns the raw result payload.
// duckduckgo.Client satisfies this.
type Searcher interface {
	Search(ctx context.Context, query string) ([]byte, error)
}

// WebSearchTool searches the web for current information. It is read-only:
// it only queries the search API and returns the result to the model.
type WebSearchTool struct {
	Searcher       Searcher
	MaxResultRunes int
}

// NewWebSearchTool creates a WebSearchTool backed by searcher.
func NewWebSearchTool(searcher Searcher) *WebSearchTool {
	return &WebSearchTool{Searcher: searcher, MaxResultRunes: DefaultWebSearchResultRunes}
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

// Execute runs the web search and returns the result payload, capped by
// MaxResultRunes on the extracted text fields. Failures are returned as
// unsuccessful results so the model can tell the user, not as hard errors.
func (t *WebSearchTool) Execute(ctx context.Context, args map[string]any) (*tools.Result, error) {
	query, _ := args["query"].(string)
	query = strings.TrimSpace(query)
	if query == "" {
		return &tools.Result{Success: false, Error: "query is required"}, nil
	}
	if t.Searcher == nil {
		return &tools.Result{Success: false, Error: "no search backend configured"}, nil
	}

	raw, err := t.Searcher.Search(ctx, query)
	if err != nil {
		metrics.WebSearchFailCount.Add(1)
		return &tools.Result{Success: false, Error: "web search failed"}, nil
	}
	metrics.WebSearchSuccessCount.Add(1)

	return &tools.Result{Success: true, Output: capSearchResult(raw, t.MaxResultRunes)}, nil
}

// capSearchResult limits the search text fed to the model. It caps the
// extracted text fields of each result (title, snippet, URL) by runes so
// the output stays valid JSON and valid UTF-8, instead of cutting the raw
// JSON bytes. A payload that is not JSON is capped as a plain rune string.
func capSearchResult(raw []byte, maxRunes int) string {
	if maxRunes <= 0 {
		return string(raw)
	}
	var payload duckduckgo.Response
	if err := json.Unmarshal(raw, &payload); err != nil {
		return truncateRunes(string(raw), maxRunes)
	}
	for i := range payload.Results {
		payload.Results[i].Text = truncateRunes(payload.Results[i].Text, maxRunes)
		payload.Results[i].Result = truncateRunes(payload.Results[i].Result, maxRunes)
		payload.Results[i].FirstURL = truncateRunes(payload.Results[i].FirstURL, maxRunes)
	}
	out, err := json.Marshal(payload)
	if err != nil {
		return truncateRunes(string(raw), maxRunes)
	}
	return string(out)
}

// truncateRunes shortens s to at most n runes.
func truncateRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n])
}

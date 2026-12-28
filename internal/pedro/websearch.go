package pedro

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/Soypete/twitch-llm-bot/duckduckgo"
	"github.com/Soypete/twitch-llm-bot/metrics"
	"github.com/haikeilabs/agentware/go/tools"
)

// WebSearchToolName is the tool name for web search, used by both the
// model and Kei (the evaluator sends the registry key). OpenAI function
// names allow [a-zA-Z0-9_-] only, so no dots.
const WebSearchToolName = "web_search"

// DefaultWebSearchFieldRunes caps each extracted text field of a search
// result.
const DefaultWebSearchFieldRunes = 512

// DefaultWebSearchOutputRunes caps the total search output fed back to the
// model.
const DefaultWebSearchOutputRunes = 4096

// maxSearchListItems is how many results and related topics are projected.
const maxSearchListItems = 5

// SearchResult is one projected web search hit: a URL, a title, and a
// snippet.
type SearchResult struct {
	URL     string `json:"url,omitempty"`
	Title   string `json:"title,omitempty"`
	Snippet string `json:"snippet,omitempty"`
}

// SearchPayload is the Pedro-owned projection of a web search response:
// the heading, the abstract, and the top results and related topics.
// Infoboxes and image metadata are dropped.
type SearchPayload struct {
	Heading       string         `json:"heading,omitempty"`
	Abstract      string         `json:"abstract,omitempty"`
	Results       []SearchResult `json:"results,omitempty"`
	RelatedTopics []SearchResult `json:"relatedTopics,omitempty"`
}

// Searcher performs a web search and returns the projected payload.
type Searcher interface {
	Search(ctx context.Context, query string) (*SearchPayload, error)
}

// WebSearchTool searches the web for current information. It is read-only:
// it only queries the search API and returns the result to the model.
type WebSearchTool struct {
	Searcher       Searcher
	MaxFieldRunes  int
	MaxOutputRunes int
}

// NewWebSearchTool creates a WebSearchTool backed by searcher.
func NewWebSearchTool(searcher Searcher) *WebSearchTool {
	return &WebSearchTool{
		Searcher:       searcher,
		MaxFieldRunes:  DefaultWebSearchFieldRunes,
		MaxOutputRunes: DefaultWebSearchOutputRunes,
	}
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

// Execute runs the web search and returns the projected result, capped by
// MaxFieldRunes per field and MaxOutputRunes in total. Failures are
// returned as unsuccessful results so the model can tell the user, not as
// hard errors.
func (t *WebSearchTool) Execute(ctx context.Context, args map[string]any) (*tools.Result, error) {
	query, _ := args["query"].(string)
	query = strings.TrimSpace(query)
	if query == "" {
		return &tools.Result{Success: false, Error: "query is required"}, nil
	}
	if t.Searcher == nil {
		return &tools.Result{Success: false, Error: "no search backend configured"}, nil
	}

	payload, err := t.Searcher.Search(ctx, query)
	if err != nil {
		metrics.WebSearchFailCount.Add(1)
		return &tools.Result{Success: false, Error: "web search failed"}, nil
	}
	metrics.WebSearchSuccessCount.Add(1)

	return &tools.Result{Success: true, Output: t.render(payload)}, nil
}

// render caps each field at MaxFieldRunes and stops adding results once
// the total reaches MaxOutputRunes, so the output stays valid JSON and
// valid UTF-8.
func (t *WebSearchTool) render(p *SearchPayload) string {
	if p == nil {
		return "{}"
	}
	fieldCap := t.MaxFieldRunes
	if fieldCap <= 0 {
		fieldCap = DefaultWebSearchFieldRunes
	}
	totalCap := t.MaxOutputRunes
	if totalCap <= 0 {
		totalCap = DefaultWebSearchOutputRunes
	}

	out := SearchPayload{
		Heading:  truncateRunes(p.Heading, fieldCap),
		Abstract: truncateRunes(p.Abstract, fieldCap),
	}
	used := len([]rune(out.Heading)) + len([]rune(out.Abstract))

	add := func(list []SearchResult) []SearchResult {
		var kept []SearchResult
		for _, r := range list {
			c := SearchResult{
				URL:     truncateRunes(r.URL, fieldCap),
				Title:   truncateRunes(r.Title, fieldCap),
				Snippet: truncateRunes(r.Snippet, fieldCap),
			}
			cost := len([]rune(c.URL)) + len([]rune(c.Title)) + len([]rune(c.Snippet))
			if used+cost > totalCap {
				break
			}
			used += cost
			kept = append(kept, c)
		}
		return kept
	}
	out.Results = add(p.Results)
	out.RelatedTopics = add(p.RelatedTopics)

	b, err := json.Marshal(out)
	if err != nil {
		return "{}"
	}
	return string(b)
}

// NewDuckDuckGoSearcher adapts a duckduckgo.Client to Searcher, projecting
// the API response into the bounded Pedro-owned shape.
func NewDuckDuckGoSearcher(client *duckduckgo.Client) Searcher {
	return &duckduckgoSearcher{client: client}
}

type duckduckgoSearcher struct {
	client *duckduckgo.Client
}

func (d *duckduckgoSearcher) Search(ctx context.Context, query string) (*SearchPayload, error) {
	raw, err := d.client.Search(ctx, query)
	if err != nil {
		return nil, err
	}
	var resp duckduckgo.Response
	if err := json.Unmarshal(raw, &resp); err != nil {
		return nil, fmt.Errorf("parse search response: %w", err)
	}
	return projectDuckDuckGo(resp), nil
}

// projectDuckDuckGo keeps the heading, the abstract, and the top
// maxSearchListItems results and related topics; everything else (infobox,
// images, icons) is dropped.
func projectDuckDuckGo(resp duckduckgo.Response) *SearchPayload {
	p := &SearchPayload{Heading: resp.Heading, Abstract: resp.Abstract}
	for i, r := range resp.Results {
		if i == maxSearchListItems {
			break
		}
		p.Results = append(p.Results, SearchResult{URL: r.FirstURL, Title: r.Text, Snippet: r.Result})
	}
	for i, r := range resp.RelatedTopics {
		if i == maxSearchListItems {
			break
		}
		p.RelatedTopics = append(p.RelatedTopics, SearchResult{URL: r.FirstURL, Title: r.Text, Snippet: r.Result})
	}
	return p
}

// truncateRunes shortens s to at most n runes.
func truncateRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n])
}

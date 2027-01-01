package pedro

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/Soypete/twitch-llm-bot/duckduckgo"
	"github.com/Soypete/twitch-llm-bot/metrics"
)

type fakeSearcher struct {
	result  *SearchPayload
	err     error
	queries []string
}

func (f *fakeSearcher) Search(_ context.Context, query string) (*SearchPayload, error) {
	f.queries = append(f.queries, query)
	return f.result, f.err
}

func expvarInt(t *testing.T, v interface{ Value() int64 }) int {
	t.Helper()
	return int(v.Value())
}

func TestWebSearchTool_definition(t *testing.T) {
	tool := NewWebSearchTool(&fakeSearcher{})

	if tool.Name() != WebSearchToolName {
		t.Errorf("Name() = %q, want %q", tool.Name(), WebSearchToolName)
	}
	if tool.Name() != "web_search" {
		t.Errorf("Name() = %q, want web_search (OpenAI names allow no dots)", tool.Name())
	}
	if tool.Description() == "" {
		t.Error("Description() is empty")
	}

	schema := tool.InputSchema()
	if schema["type"] != "object" {
		t.Errorf("schema type = %v, want object", schema["type"])
	}
	props, ok := schema["properties"].(map[string]any)
	if !ok {
		t.Fatal("schema has no properties")
	}
	if _, ok := props["query"]; !ok {
		t.Error("schema has no query property")
	}
	required, _ := schema["required"].([]string)
	if len(required) != 1 || required[0] != "query" {
		t.Errorf("required = %v, want [query]", required)
	}

	scope := tool.KeiScope()
	if scope.OperationClass != "read" {
		t.Errorf("KeiScope().OperationClass = %q, want read", scope.OperationClass)
	}
}

func TestWebSearchTool_execute_success(t *testing.T) {
	searcher := &fakeSearcher{result: &SearchPayload{Abstract: "Go is a language."}}
	tool := NewWebSearchTool(searcher)

	res, err := tool.Execute(context.Background(), map[string]any{"query": "go language"})
	if err != nil {
		t.Fatalf("Execute() error = %v", err)
	}
	if !res.Success {
		t.Fatalf("Execute() success = false, err = %q", res.Error)
	}
	if res.Output != `{"abstract":"Go is a language."}` {
		t.Errorf("Execute() output = %q", res.Output)
	}
	if len(searcher.queries) != 1 || searcher.queries[0] != "go language" {
		t.Errorf("searcher queries = %v", searcher.queries)
	}
}

func TestWebSearchTool_execute_emptyQuery(t *testing.T) {
	searcher := &fakeSearcher{}
	tool := NewWebSearchTool(searcher)

	res, err := tool.Execute(context.Background(), map[string]any{"query": "   "})
	if err != nil {
		t.Fatalf("Execute() error = %v", err)
	}
	if res.Success {
		t.Error("Execute() success = true for empty query")
	}
	if len(searcher.queries) != 0 {
		t.Errorf("searcher called %d times, want 0", len(searcher.queries))
	}
}

func TestWebSearchTool_execute_missingQuery(t *testing.T) {
	tool := NewWebSearchTool(&fakeSearcher{})

	res, err := tool.Execute(context.Background(), map[string]any{})
	if err != nil {
		t.Fatalf("Execute() error = %v", err)
	}
	if res.Success {
		t.Error("Execute() success = true for missing query")
	}
}

func TestWebSearchTool_execute_searchError(t *testing.T) {
	before := expvarInt(t, metrics.WebSearchFailCount)
	tool := NewWebSearchTool(&fakeSearcher{err: errors.New("api down")})

	res, err := tool.Execute(context.Background(), map[string]any{"query": "go"})
	if err != nil {
		t.Fatalf("Execute() error = %v, want unsuccessful result instead", err)
	}
	if res.Success {
		t.Error("Execute() success = true for search error")
	}
	if res.Error == "" {
		t.Error("Execute() error message is empty")
	}
	if got := expvarInt(t, metrics.WebSearchFailCount); got != before+1 {
		t.Errorf("WebSearchFailCount = %d, want %d", got, before+1)
	}
}

func TestWebSearchTool_execute_resultCapped(t *testing.T) {
	// A payload whose abstract and related topics exceed the caps. Fields
	// are capped per field by runes, the total is capped by dropping
	// results, and the output must stay valid JSON and valid UTF-8.
	long := strings.Repeat("é", 600)
	payload := &SearchPayload{
		Heading:  "Go",
		Abstract: long,
		RelatedTopics: []SearchResult{
			{URL: long, Title: long, Snippet: long},
			{URL: long, Title: long, Snippet: long},
			{URL: long, Title: long, Snippet: long},
		},
	}
	tool := NewWebSearchTool(&fakeSearcher{result: payload})
	tool.MaxFieldRunes = 100
	tool.MaxContentRunes = 500

	res, err := tool.Execute(context.Background(), map[string]any{"query": "go"})
	if err != nil {
		t.Fatalf("Execute() error = %v", err)
	}
	if !res.Success {
		t.Fatalf("Execute() success = false")
	}
	if !utf8.ValidString(res.Output) {
		t.Error("output is not valid UTF-8")
	}
	var back SearchPayload
	if err := json.Unmarshal([]byte(res.Output), &back); err != nil {
		t.Fatalf("output is not valid JSON: %v", err)
	}
	if runes := len([]rune(back.Abstract)); runes != 100 {
		t.Errorf("abstract runes = %d, want 100", runes)
	}
	// The abstract (100) plus one related topic (300) fits in 500; the
	// second does not.
	if len(back.RelatedTopics) != 1 {
		t.Fatalf("relatedTopics = %d, want 1 (total cap)", len(back.RelatedTopics))
	}
	for name, got := range map[string]string{
		"URL":     back.RelatedTopics[0].URL,
		"Title":   back.RelatedTopics[0].Title,
		"Snippet": back.RelatedTopics[0].Snippet,
	} {
		if runes := len([]rune(got)); runes != 100 {
			t.Errorf("%s runes = %d, want 100", name, runes)
		}
	}
}

func TestDuckDuckGoSearcher_projectsTopFive(t *testing.T) {
	// Seven results and seven related topics, plus an infobox: the
	// projection keeps the top five of each and drops the infobox.
	var results, topics []string
	for i := 0; i < 7; i++ {
		results = append(results, fmt.Sprintf(`{"FirstURL":"https://example.com/%d","Result":"snippet %d","Text":"title %d"}`, i, i, i))
		topics = append(topics, fmt.Sprintf(`{"FirstURL":"https://topic.example.com/%d","Result":"topic snippet %d","Text":"topic %d"}`, i, i, i))
	}
	body := fmt.Sprintf(`{"Heading":"Go","Abstract":"A language.","Infobox":{"content":[{"label":"junk"}]},"Results":[%s],"RelatedTopics":[%s]}`,
		strings.Join(results, ","), strings.Join(topics, ","))
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(body))
	}))
	defer server.Close()

	searcher := NewDuckDuckGoSearcher(&duckduckgo.Client{BaseURL: server.URL, HTTPClient: server.Client()})
	p, err := searcher.Search(context.Background(), "go")
	if err != nil {
		t.Fatalf("Search() error = %v", err)
	}
	if p.Heading != "Go" || p.Abstract != "A language." {
		t.Errorf("heading/abstract = %q/%q", p.Heading, p.Abstract)
	}
	if len(p.Results) != 5 {
		t.Errorf("results = %d, want 5", len(p.Results))
	}
	if len(p.RelatedTopics) != 5 {
		t.Errorf("relatedTopics = %d, want 5", len(p.RelatedTopics))
	}
	if p.Results[0].URL != "https://example.com/0" || p.Results[0].Title != "title 0" || p.Results[0].Snippet != "snippet 0" {
		t.Errorf("results[0] = %+v", p.Results[0])
	}
	if p.Results[4].URL != "https://example.com/4" {
		t.Errorf("results[4] = %+v, want the 5th result", p.Results[4])
	}
	if p.RelatedTopics[0].URL != "https://topic.example.com/0" {
		t.Errorf("relatedTopics[0] = %+v", p.RelatedTopics[0])
	}
}

func TestWebSearchTool_execute_noSearcher(t *testing.T) {
	tool := &WebSearchTool{}

	res, err := tool.Execute(context.Background(), map[string]any{"query": "go"})
	if err != nil {
		t.Fatalf("Execute() error = %v", err)
	}
	if res.Success {
		t.Error("Execute() success = true with no searcher")
	}
}

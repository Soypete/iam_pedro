package pedro

import (
	"context"
	"errors"
	"testing"

	"github.com/Soypete/twitch-llm-bot/metrics"
)

type fakeSearcher struct {
	result  []byte
	err     error
	queries []string
}

func (f *fakeSearcher) Search(query string) ([]byte, error) {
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
	if WebSearchKeiName != "web.search" {
		t.Errorf("WebSearchKeiName = %q, want web.search", WebSearchKeiName)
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
	searcher := &fakeSearcher{result: []byte(`{"Abstract":"Go is a language."}`)}
	tool := NewWebSearchTool(searcher)

	res, err := tool.Execute(context.Background(), map[string]any{"query": "go language"})
	if err != nil {
		t.Fatalf("Execute() error = %v", err)
	}
	if !res.Success {
		t.Fatalf("Execute() success = false, err = %q", res.Error)
	}
	if res.Output != `{"Abstract":"Go is a language."}` {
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
	big := make([]byte, 10_000)
	for i := range big {
		big[i] = 'a'
	}
	tool := NewWebSearchTool(&fakeSearcher{result: big})
	tool.MaxResultBytes = 100

	res, err := tool.Execute(context.Background(), map[string]any{"query": "go"})
	if err != nil {
		t.Fatalf("Execute() error = %v", err)
	}
	if !res.Success {
		t.Fatalf("Execute() success = false")
	}
	if len(res.Output) != 100 {
		t.Errorf("output length = %d, want 100", len(res.Output))
	}
}

func TestWebSearchTool_execute_noSearcher(t *testing.T) {
	tool := &WebSearchTool{MaxResultBytes: DefaultWebSearchResultBytes}

	res, err := tool.Execute(context.Background(), map[string]any{"query": "go"})
	if err != nil {
		t.Fatalf("Execute() error = %v", err)
	}
	if res.Success {
		t.Error("Execute() success = true with no searcher")
	}
}

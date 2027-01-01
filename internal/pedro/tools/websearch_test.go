package tools

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/Soypete/twitch-llm-bot/internal/pedro"
)

type fakeSearcher struct {
	payload *pedro.SearchPayload
	err     error
	queries []string
}

func (f *fakeSearcher) Search(_ context.Context, q string) (*pedro.SearchPayload, error) {
	f.queries = append(f.queries, q)
	return f.payload, f.err
}

func TestWebSearch_sameBehaviourAsBefore(t *testing.T) {
	long := strings.Repeat("x", pedro.DefaultWebSearchFieldRunes*2)
	payload := &pedro.SearchPayload{Heading: "Go", Abstract: long, Results: []pedro.SearchResult{{URL: "https://go.dev", Title: "Go", Snippet: long}}}
	tests := []struct {
		name string
		args map[string]any
		err  error
	}{
		{name: "result", args: map[string]any{"query": "go 1.27"}},
		{name: "empty query", args: map[string]any{"query": "  "}},
		{name: "search error", args: map[string]any{"query": "go"}, err: errors.New("down")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := repoCatalog(t)
			tool, err := NewWebSearch(c, &fakeSearcher{payload: payload, err: tt.err})
			if err != nil {
				t.Fatalf("NewWebSearch() error = %v", err)
			}
			legacy := pedro.NewWebSearchTool(&fakeSearcher{payload: payload, err: tt.err})
			got, gerr := tool.Execute(context.Background(), tt.args)
			want, werr := legacy.Execute(context.Background(), tt.args)
			if gerr != nil || werr != nil {
				t.Fatalf("errors = %v, %v", gerr, werr)
			}
			if !reflect.DeepEqual(got, want) {
				t.Errorf("template tool = %+v, legacy tool = %+v", got, want)
			}
		})
	}
}

func TestWebSearch_nameFromTemplate(t *testing.T) {
	tool, err := NewWebSearch(repoCatalog(t), &fakeSearcher{})
	if err != nil {
		t.Fatalf("NewWebSearch() error = %v", err)
	}
	if tool.Name() != "web_search" || tool.ToolSpec().Service != "web" {
		t.Errorf("name = %q, service = %q", tool.Name(), tool.ToolSpec().Service)
	}
}

// TestWebSearch_handlerMatchesTemplate keeps pedro.WebSearchTool's own
// definition equal to configs/tools/web_search.json, so the two contracts
// cannot drift while the handler still carries one.
func TestWebSearch_handlerMatchesTemplate(t *testing.T) {
	spec, ok := repoCatalog(t).Spec(WebSearchName)
	if !ok {
		t.Fatalf("no %s template", WebSearchName)
	}
	handler := pedro.NewWebSearchTool(&fakeSearcher{})
	if handler.Name() != spec.Name {
		t.Errorf("Name = %q, template %q", handler.Name(), spec.Name)
	}
	if handler.Description() != spec.Description {
		t.Errorf("Description = %q, template %q", handler.Description(), spec.Description)
	}
	if got, want := normJSON(t, handler.InputSchema()), normJSON(t, spec.Parameters); !reflect.DeepEqual(got, want) {
		t.Errorf("InputSchema = %v, template %v", got, want)
	}
	scope := handler.KeiScope()
	if scope.Service != spec.Service || scope.Source != spec.Source || scope.OperationClass != spec.OperationClass {
		t.Errorf("KeiScope = %+v, template service %q source %q operation class %q", scope, spec.Service, spec.Source, spec.OperationClass)
	}
	if len(scope.RequiredCapabilities) != 0 || len(scope.ResourceTypes) != 0 {
		t.Errorf("KeiScope has capabilities or resource types the template does not: %+v", scope)
	}
}

func normJSON(t *testing.T, v any) any {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	var out any
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

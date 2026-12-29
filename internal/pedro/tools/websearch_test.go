package tools

import (
	"context"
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

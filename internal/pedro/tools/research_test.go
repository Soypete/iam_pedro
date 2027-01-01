package tools

import (
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/haikeilabs/agentware/go/toolspec"
)

func TestNewResearch_offersOnlyAvailableSources(t *testing.T) {
	tests := []struct {
		name    string
		offered []string
		want    []string
	}{
		{name: "all", offered: []string{WebSearchName, InfoLookupName, GitHubReadName, HistorySearchName}, want: []string{"github_kind", "github_repo", "history_query", "info_topic", "web_query"}},
		{name: "shipped default", offered: []string{WebSearchName, InfoLookupName}, want: []string{"info_topic", "web_query"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := repoCatalog(t)
			tool, err := NewResearch(c, tt.offered, ResearchConfig{})
			if err != nil {
				t.Fatalf("NewResearch() error = %v", err)
			}
			props := tool.ToolSpec().Parameters["properties"].(map[string]any)
			if got := slices.Sorted(maps.Keys(props)); !slices.Equal(got, tt.want) {
				t.Errorf("parameters = %v, want %v", got, tt.want)
			}
			spec, _ := c.Spec(ResearchName)
			if got := len(spec.Parameters["properties"].(map[string]any)); got != 5 {
				t.Errorf("the catalog's template now has %d parameters", got)
			}
		})
	}
}

func TestNewResearch_rejects(t *testing.T) {
	offered := []string{WebSearchName, InfoLookupName}
	edit := func(change func(props map[string]any)) *Catalog {
		c := repoCatalog(t)
		spec, _ := c.Spec(ResearchName)
		change(spec.Parameters["properties"].(map[string]any))
		return c
	}
	tests := []struct {
		name    string
		catalog *Catalog
		offered []string
		cfg     ResearchConfig
		wantErr string
	}{
		{name: "no template", catalog: &Catalog{specs: map[string]toolspec.ToolSpec{}}, offered: offered, wantErr: "no template"},
		{name: "no sources", catalog: repoCatalog(t), wantErr: "no sources"},
		{name: "missing parameter", catalog: edit(func(p map[string]any) { delete(p, "web_query") }), offered: offered, wantErr: "web_query"},
		{name: "parameter without a source", catalog: edit(func(p map[string]any) { p["discord_query"] = map[string]any{"type": "string"} }), offered: offered, wantErr: "discord_query"},
		{name: "other topics than info_lookup", catalog: edit(func(p map[string]any) { p["info_topic"] = map[string]any{"enum": []any{"links"}} }), offered: offered, wantErr: "info_topic"},
		{name: "other kinds than github_read", catalog: edit(func(p map[string]any) { p["github_kind"] = map[string]any{"enum": []any{"readme"}} }), offered: offered, wantErr: "github_kind"},
		{name: "every slot reserved", catalog: repoCatalog(t), offered: offered, cfg: ResearchConfig{Summaries: true, ModelSlots: 2, ReservedSlots: 2}, wantErr: "slots"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := NewResearch(tt.catalog, tt.offered, tt.cfg)
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("NewResearch() error = %v, want %q", err, tt.wantErr)
			}
		})
	}
}

// Every source sends its tool only arguments the tool's template has.
func TestResearchSources_args(t *testing.T) {
	args := map[string]any{"history_query": " h ", "web_query": "w", "info_topic": "links", "github_repo": "o/r", "channel": "other"}
	want := map[string]map[string]any{
		HistorySearchName: {"query": "h"},
		WebSearchName:     {"query": "w"},
		InfoLookupName:    {"topic": "links"},
		GitHubReadName:    {"repo": "o/r", "kind": "readme"},
	}
	c := repoCatalog(t)
	for _, s := range researchSources {
		got, ok := s.Args(args)
		if !ok || !reflect.DeepEqual(got, want[s.Tool]) {
			t.Errorf("%s args = %v, %v, want %v", s.Name, got, ok, want[s.Tool])
		}
		spec, _ := c.Spec(s.Tool)
		for key := range got {
			if spec.Parameters["properties"].(map[string]any)[key] == nil {
				t.Errorf("%s sends %q, which %s does not take", s.Name, key, s.Tool)
			}
		}
		if _, ok := s.Args(map[string]any{}); ok {
			t.Errorf("%s is asked without its argument", s.Name)
		}
	}
}

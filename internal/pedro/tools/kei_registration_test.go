package tools

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/Soypete/twitch-llm-bot/internal/pedro"
	"github.com/haikeilabs/agentware/go/toolspec"
)

// TestKeiRegistration_pinsAuthorizationFields pins, per tool, the exact
// authorization fields of the tool manifest the agent sends to kei-proxy
// (Agent.RegisterTools sends each SpecTool's ToolSpec as is). Everything
// on the wire except the model-facing name, description and parameters is
// compared, so a new or changed field fails here. Template permissions are
// not on the wire: today they only set operation_class.
func TestKeiRegistration_pinsAuthorizationFields(t *testing.T) {
	allowFile := filepath.Join(t.TempDir(), "allow.yaml")
	if err := os.WriteFile(allowFile, []byte("repos:\n  - Soypete/iam_pedro\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	paths := DefaultChatPaths(filepath.Dir(repoConfigs))
	paths.GitHubAllowlistFile = allowFile
	built, err := NewChatTools(paths, ChatBackends{Searcher: &fakeSearcher{}, Embedder: &fakeEmbedder{}, Archive: &fakeArchive{}})
	if err != nil {
		t.Fatalf("NewChatTools() error = %v", err)
	}
	var specs []toolspec.ToolSpec
	for _, tl := range built {
		st, ok := tl.(pedro.SpecTool)
		if !ok {
			t.Fatalf("%s is not a SpecTool", tl.Name())
		}
		specs = append(specs, st.ToolSpec())
	}
	raw, err := toolspec.MarshalManifestV4(specs, toolspec.SyncModeReplace)
	if err != nil {
		t.Fatalf("MarshalManifestV4() error = %v", err)
	}
	var manifest map[string]any
	if err := json.Unmarshal(raw, &manifest); err != nil {
		t.Fatal(err)
	}
	wireTools, _ := manifest["tools"].([]any)

	harness := func(name string) map[string]any {
		return map[string]any{"harness_executor": map[string]any{"executor": HarnessExecutorName, "registration": name}}
	}
	want := map[string]map[string]any{
		WebSearchName:     {"service": "web", "source": "web", "enabled": true, "operation_class": "read", "route": harness(WebSearchName)},
		InfoLookupName:    {"service": "info", "source": "info", "enabled": true, "operation_class": "read", "route": harness(InfoLookupName)},
		GitHubReadName:    {"service": "github", "source": "github", "enabled": true, "operation_class": "read", "route": harness(GitHubReadName)},
		HistorySearchName: {"service": "history", "source": "history", "enabled": true, "operation_class": "read", "route": harness(HistorySearchName)},
		ResearchName:      {"service": "research", "source": "research", "enabled": true, "operation_class": "read", "route": harness(ResearchName)},
	}
	if len(wireTools) != len(want) {
		t.Fatalf("manifest has %d tools, want %d:\n%s", len(wireTools), len(want), raw)
	}
	for _, wt := range wireTools {
		fields, _ := wt.(map[string]any)
		name, _ := fields["name"].(string)
		got := map[string]any{}
		for k, v := range fields {
			switch k {
			case "name", "description", "parameters":
			default:
				got[k] = v
			}
		}
		exp, ok := want[name]
		if !ok {
			t.Errorf("unexpected tool %q in the manifest", name)
			continue
		}
		if !reflect.DeepEqual(got, exp) {
			gb, _ := json.Marshal(got)
			eb, _ := json.Marshal(exp)
			t.Errorf("%s authorization fields:\n got %s\nwant %s", name, gb, eb)
		}
	}
}

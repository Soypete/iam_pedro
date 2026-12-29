package tools

import (
	"path/filepath"
	"slices"
	"testing"
)

func TestBuildChatTools(t *testing.T) {
	base := ChatConfig{
		TemplatesDir:    filepath.Join(repoConfigs, "tools"),
		InfoDir:         filepath.Join(repoConfigs, "info"),
		GitHubAllowlist: filepath.Join(repoConfigs, "tools", "github-allowlist.yaml"),
		Searcher:        &fakeSearcher{},
	}
	withHistory := base
	withHistory.History = &HistorySearchConfig{Embedder: &fakeEmbedder{}, Archive: &fakeArchive{}}
	noSearcher := base
	noSearcher.Searcher = nil
	badInfo := base
	badInfo.InfoDir = t.TempDir()

	tests := []struct {
		name    string
		cfg     ChatConfig
		want    []string
		wantErr bool
	}{
		{name: "no embeddings URL: no history_search", cfg: base, want: []string{WebSearchName, InfoLookupName, GitHubReadName}},
		{name: "with history", cfg: withHistory, want: []string{WebSearchName, InfoLookupName, GitHubReadName, HistorySearchName}},
		{name: "no searcher", cfg: noSearcher, wantErr: true},
		{name: "no info files", cfg: badInfo, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := BuildChatTools(tt.cfg)
			if (err != nil) != tt.wantErr {
				t.Fatalf("BuildChatTools() error = %v, wantErr %v", err, tt.wantErr)
			}
			var names []string
			for _, tl := range got {
				names = append(names, tl.Name())
			}
			if !slices.Equal(names, tt.want) {
				t.Errorf("tools = %v, want %v", names, tt.want)
			}
		})
	}
}

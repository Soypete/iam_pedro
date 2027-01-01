package tools

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestBuildChatTools(t *testing.T) {
	base := ChatConfig{
		TemplatesDir:        filepath.Join(repoConfigs, "tools"),
		InfoDir:             filepath.Join(repoConfigs, "info"),
		GitHubAllowlistFile: filepath.Join(repoConfigs, "tools", "github-allowlist.yaml"),
		Searcher:            &fakeSearcher{},
	}
	allowFile := filepath.Join(t.TempDir(), "allow.yaml")
	if err := os.WriteFile(allowFile, []byte("repos:\n  - Soypete/iam_pedro\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	withRepos := base
	withRepos.GitHubAllowlistFile = allowFile
	noAllowFile := base
	noAllowFile.GitHubAllowlistFile = ""
	missingAllowFile := base
	missingAllowFile.GitHubAllowlistFile = filepath.Join(t.TempDir(), "missing.yaml")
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
		{name: "shipped config: empty allowlist, no embeddings URL", cfg: base, want: []string{WebSearchName, InfoLookupName}},
		{name: "allowlisted repos offer github_read", cfg: withRepos, want: []string{WebSearchName, InfoLookupName, GitHubReadName}},
		{name: "no allowlist file denies all", cfg: noAllowFile, want: []string{WebSearchName, InfoLookupName}},
		{name: "missing allowlist file", cfg: missingAllowFile, wantErr: true},
		{name: "with history", cfg: withHistory, want: []string{WebSearchName, InfoLookupName, HistorySearchName}},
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

func TestNewChatTools(t *testing.T) {
	paths := DefaultChatPaths(filepath.Dir(repoConfigs))
	tests := []struct {
		name     string
		backends ChatBackends
		want     []string
		wantErr  bool
	}{
		{name: "no embedder: history_search is off", backends: ChatBackends{Searcher: &fakeSearcher{}, Archive: &fakeArchive{}}, want: []string{WebSearchName, InfoLookupName}},
		{name: "embedder turns history_search on", backends: ChatBackends{Searcher: &fakeSearcher{}, Embedder: &fakeEmbedder{}, Archive: &fakeArchive{}}, want: []string{WebSearchName, InfoLookupName, HistorySearchName}},
		{name: "embedder without a store", backends: ChatBackends{Searcher: &fakeSearcher{}, Embedder: &fakeEmbedder{}}, wantErr: true},
		{name: "no searcher", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := NewChatTools(paths, tt.backends)
			if (err != nil) != tt.wantErr {
				t.Fatalf("NewChatTools() error = %v, wantErr %v", err, tt.wantErr)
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

// The bot's flag defaults are these paths; its container mounts them there.
func TestDefaultChatPaths(t *testing.T) {
	want := ChatPaths{
		TemplatesDir:        filepath.FromSlash("configs/tools"),
		InfoDir:             filepath.FromSlash("configs/info"),
		GitHubAllowlistFile: filepath.FromSlash("configs/tools/github-allowlist.yaml"),
	}
	if got := DefaultChatPaths(""); got != want {
		t.Errorf("DefaultChatPaths(\"\") = %+v, want %+v", got, want)
	}
}

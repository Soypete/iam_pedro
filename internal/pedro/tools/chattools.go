package tools

import (
	"fmt"
	"path/filepath"

	"github.com/Soypete/twitch-llm-bot/internal/history"
	"github.com/Soypete/twitch-llm-bot/internal/pedro"
	aw "github.com/haikeilabs/agentware/go/tools"
)

// ChatConfig is everything Pedro's Twitch chat tools need at startup.
type ChatConfig struct {
	// TemplatesDir holds the *.json call templates (configs/tools).
	TemplatesDir string
	// InfoDir holds the info_lookup facts (configs/info).
	InfoDir string
	// GitHubAllowlistFile is the path of the github_read allowlist
	// (configs/tools/github-allowlist.yaml). An empty path, like a file
	// with no repos, denies every repository, and then github_read is not
	// offered to the model at all.
	GitHubAllowlistFile string
	// GitHubBaseURL overrides the GitHub API root. Empty means
	// DefaultGitHubAPI.
	GitHubBaseURL string
	// Searcher backs web_search.
	Searcher pedro.Searcher
	// History wires history_search. Nil means history_search is not
	// registered (no embeddings URL is configured).
	History *HistorySearchConfig
}

// ChatPaths are the files Pedro's chat tools are configured from.
type ChatPaths struct {
	// TemplatesDir, InfoDir and GitHubAllowlistFile are as in ChatConfig.
	TemplatesDir        string
	InfoDir             string
	GitHubAllowlistFile string
}

// DefaultChatPaths are the shipped files, under the repository root (or the
// bot's working directory, as "").
func DefaultChatPaths(root string) ChatPaths {
	return ChatPaths{
		TemplatesDir:        filepath.Join(root, "configs", "tools"),
		InfoDir:             filepath.Join(root, "configs", "info"),
		GitHubAllowlistFile: filepath.Join(root, "configs", "tools", "github-allowlist.yaml"),
	}
}

// ChatBackends are the services behind the chat tools.
type ChatBackends struct {
	// Searcher backs web_search. Required.
	Searcher pedro.Searcher
	// Embedder turns history_search on. Nil means it is not offered, and
	// Live and Archive are then ignored.
	Embedder Embedder
	// Live and Archive are the stores history_search reads; it needs at
	// least one. Leave an unused one nil.
	Live    history.LiveSearcher
	Archive history.ArchiveSearcher
}

// NewChatTools is how Pedro's Twitch chat tools are wired: the bot and the
// offline evals both call it, so they offer the model the same tools.
func NewChatTools(paths ChatPaths, backends ChatBackends) ([]aw.Tool, error) {
	cfg := ChatConfig{
		TemplatesDir:        paths.TemplatesDir,
		InfoDir:             paths.InfoDir,
		GitHubAllowlistFile: paths.GitHubAllowlistFile,
		Searcher:            backends.Searcher,
	}
	if backends.Embedder != nil {
		cfg.History = &HistorySearchConfig{
			Embedder: backends.Embedder,
			Live:     backends.Live,
			Archive:  backends.Archive,
		}
	}
	return BuildChatTools(cfg)
}

// BuildChatTools loads the templates and binds the chat tools: web_search
// and info_lookup always, github_read when the allowlist names at least
// one repository, and history_search when History is set. A bad template,
// info file or allowlist is a startup error.
func BuildChatTools(cfg ChatConfig) ([]aw.Tool, error) {
	catalog, err := LoadCatalog(cfg.TemplatesDir)
	if err != nil {
		return nil, err
	}
	topics, err := LoadInfo(cfg.InfoDir)
	if err != nil {
		return nil, err
	}
	allow, err := LoadGitHubAllowlist(cfg.GitHubAllowlistFile)
	if err != nil {
		return nil, err
	}
	if cfg.Searcher == nil {
		return nil, fmt.Errorf("tools: web search needs a searcher")
	}

	var out []aw.Tool
	add := func(t pedro.SpecTool, err error) error {
		if err != nil {
			return err
		}
		out = append(out, t)
		return nil
	}
	if err := add(NewWebSearch(catalog, cfg.Searcher)); err != nil {
		return nil, err
	}
	if err := add(NewInfoLookup(catalog, topics)); err != nil {
		return nil, err
	}
	if allow.Len() > 0 {
		if err := add(NewGitHubRead(catalog, GitHubReadConfig{Allowlist: allow, BaseURL: cfg.GitHubBaseURL})); err != nil {
			return nil, err
		}
	}
	if cfg.History != nil {
		if err := add(NewHistorySearch(catalog, *cfg.History)); err != nil {
			return nil, err
		}
	}
	return out, nil
}

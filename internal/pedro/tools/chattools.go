package tools

import (
	"fmt"
	"path/filepath"

	"github.com/Soypete/twitch-llm-bot/internal/history"
	"github.com/Soypete/twitch-llm-bot/internal/pedro"
	aw "github.com/haikeilabs/agentware/go/tools"
)

// ChatPaths are the files Pedro's chat tools are configured from.
type ChatPaths struct {
	// TemplatesDir holds the *.json call templates (configs/tools).
	TemplatesDir string
	// InfoDir holds the info_lookup facts (configs/info).
	InfoDir string
	// GitHubAllowlistFile is the path of the github_read allowlist
	// (configs/tools/github-allowlist.yaml). An empty path, like a file
	// with no repos, denies every repository, and then github_read is not
	// offered to the model at all.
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
	// GitHubBaseURL overrides the GitHub API root. Empty means
	// DefaultGitHubAPI.
	GitHubBaseURL string
	// Research tunes the research tool.
	Research ResearchConfig
}

// chatConfig is the merged input of buildChatTools. A nil History means
// history_search is not offered.
type chatConfig struct {
	ChatPaths
	GitHubBaseURL string
	Searcher      pedro.Searcher
	History       *HistorySearchConfig
	Research      ResearchConfig
}

// NewChatTools is how Pedro's Twitch chat tools are wired: the bot and the
// offline evals both call it, so they offer the model the same tools.
// See buildChatTools for which tools it offers and when it fails.
func NewChatTools(paths ChatPaths, backends ChatBackends) ([]aw.Tool, error) {
	cfg := chatConfig{ChatPaths: paths, GitHubBaseURL: backends.GitHubBaseURL, Searcher: backends.Searcher, Research: backends.Research}
	if backends.Embedder != nil {
		cfg.History = &HistorySearchConfig{
			Embedder: backends.Embedder,
			Live:     backends.Live,
			Archive:  backends.Archive,
		}
	}
	return buildChatTools(cfg)
}

// buildChatTools loads the templates and binds the chat tools: web_search
// and info_lookup always, github_read when the allowlist names at least
// one repository, and history_search when History is set. research comes last
// and covers the tools before it. A bad template, info file or allowlist is a
// startup error.
func buildChatTools(cfg chatConfig) ([]aw.Tool, error) {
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
	offered := make([]string, 0, len(out))
	for _, t := range out {
		offered = append(offered, t.Name())
	}
	if err := add(NewResearch(catalog, offered, cfg.Research)); err != nil {
		return nil, err
	}
	return out, nil
}

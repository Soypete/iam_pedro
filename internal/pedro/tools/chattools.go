package tools

import (
	"fmt"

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

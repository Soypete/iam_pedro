package tools

import (
	"github.com/Soypete/twitch-llm-bot/internal/pedro"
)

// WebSearchName is the web search template's name. It stays the name #132
// chose, shared by the model and Kei.
const WebSearchName = pedro.WebSearchToolName

// NewWebSearch binds the web_search template to Pedro's existing web
// search tool, so the result caps and behaviour are unchanged; only the
// name, description and schema now come from the template.
func NewWebSearch(c *Catalog, searcher pedro.Searcher) (pedro.SpecTool, error) {
	return c.Bind(WebSearchName, pedro.NewWebSearchTool(searcher))
}

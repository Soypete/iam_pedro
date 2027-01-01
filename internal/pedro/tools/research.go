package tools

import (
	"fmt"
	"log/slog"
	"maps"
	"slices"

	"github.com/Soypete/twitch-llm-bot/internal/pedro"
	"github.com/Soypete/twitch-llm-bot/internal/pedro/research"
)

// ResearchName is the research template's name.
const ResearchName = "research"

// ResearchConfig tunes the research tool. The zero value asks the sources
// and makes no model calls.
type ResearchConfig struct {
	// Summaries lets subagents shorten long results with the chat model.
	Summaries bool
	// ModelSlots is how many requests the model server runs at once, and
	// ReservedSlots how many of those stay free for chat replies. They
	// limit summaries. Zero means the defaults of package research.
	ModelSlots    int
	ReservedSlots int
	// Logger defaults to slog.Default().
	Logger *slog.Logger
}

// researchSource is a source and the template parameters that belong to it.
type researchSource struct {
	research.Source
	params []string
}

// researchSources are all the sources research knows. A Discord source needs
// a governed Discord tool, an entry here and its parameter in the template.
var researchSources = []researchSource{
	textSource("history", HistorySearchName, "history_query", "query"),
	textSource("web", WebSearchName, "web_query", "query"),
	textSource("info", InfoLookupName, infoTopicParam, "topic"),
	{
		Source: research.Source{Name: "github", Tool: GitHubReadName, Args: func(args map[string]any) (map[string]any, bool) {
			repo, kind := stringArg(args, "github_repo"), stringArg(args, githubKindParam)
			if kind == "" {
				kind = "readme"
			}
			return map[string]any{"repo": repo, "kind": kind}, repo != ""
		}},
		params: []string{"github_repo", githubKindParam},
	},
}

// Parameters whose enum must match the source tool's; see sameEnum.
const (
	infoTopicParam  = "info_topic"
	githubKindParam = "github_kind"
)

// textSource is a source whose tool takes one string, toolArg, which
// research takes as param.
func textSource(name, tool, param, toolArg string) researchSource {
	return researchSource{
		Source: research.Source{Name: name, Tool: tool, Args: func(args map[string]any) (map[string]any, bool) {
			value := stringArg(args, param)
			return map[string]any{toolArg: value}, value != ""
		}},
		params: []string{param},
	}
}

// NewResearch binds the research template to the sources whose tool is in
// offered, the names of the agent's other tools. The parameters of the other
// sources are removed from the schema, so the model is not offered a source
// Pedro does not have.
func NewResearch(c *Catalog, offered []string, cfg ResearchConfig) (pedro.SpecTool, error) {
	spec, ok := c.Spec(ResearchName)
	if !ok {
		return nil, fmt.Errorf("tools: no template named %q", ResearchName)
	}
	if err := sameEnum(c, infoTopicParam, InfoLookupName, "topic"); err != nil {
		return nil, err
	}
	if err := sameEnum(c, githubKindParam, GitHubReadName, "kind"); err != nil {
		return nil, err
	}
	template, _ := spec.Parameters["properties"].(map[string]any)
	known := map[string]bool{}
	props := map[string]any{}
	var sources []research.Source
	for _, s := range researchSources {
		available := slices.Contains(offered, s.Tool)
		if available {
			sources = append(sources, s.Source)
		}
		for _, p := range s.params {
			if template[p] == nil {
				return nil, fmt.Errorf("tools: the research template has no parameter %q", p)
			}
			known[p] = true
			if available {
				props[p] = template[p]
			}
		}
	}
	for p := range template {
		if !known[p] {
			return nil, fmt.Errorf("tools: research template parameter %q belongs to no source", p)
		}
	}

	var limiter *research.ModelLimiter
	if cfg.Summaries {
		var err error
		if limiter, err = research.NewModelLimiter(cfg.ModelSlots, cfg.ReservedSlots); err != nil {
			return nil, err
		}
	}
	coordinator, err := research.New(research.Config{ToolName: ResearchName, Sources: sources, Limiter: limiter, Logger: cfg.Logger})
	if err != nil {
		return nil, err
	}
	// The catalog's spec is shared, so change a copy.
	spec.Parameters = maps.Clone(spec.Parameters)
	spec.Parameters["properties"] = props
	return &templateTool{spec: spec, handler: coordinator}, nil
}

// sameEnum requires research's parameter param to allow exactly the values that
// the named tool's parameter toolParam does, so research cannot offer a value
// the tool refuses.
func sameEnum(c *Catalog, param, tool, toolParam string) error {
	got, err := c.enum(ResearchName, param)
	if err != nil {
		return err
	}
	want, err := c.enum(tool, toolParam)
	if err != nil {
		return err
	}
	if !slices.Equal(got, want) {
		return fmt.Errorf("tools: research %s enum %v does not match %s's %s %v", param, got, tool, toolParam, want)
	}
	return nil
}

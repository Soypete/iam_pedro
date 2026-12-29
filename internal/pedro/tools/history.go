package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/Soypete/twitch-llm-bot/ai"
	"github.com/Soypete/twitch-llm-bot/internal/history"
	"github.com/Soypete/twitch-llm-bot/internal/pedro"
	"github.com/haikeilabs/agentware/go/middleware"
	aw "github.com/haikeilabs/agentware/go/tools"
)

// HistorySearchName is the history search template's name.
const HistorySearchName = "history_search"

// History search caps.
const (
	// DefaultHistoryResults is how many hits each store returns.
	DefaultHistoryResults = 5
	// DefaultHistoryFieldRunes caps each message or summary text.
	DefaultHistoryFieldRunes = 280
	// DefaultHistoryOutputRunes caps the total text returned.
	DefaultHistoryOutputRunes = 4096
)

// Embedder turns the search query into a vector. The production one is
// history.OpenAIEmbedder against pedro-embeddings (/v1/embeddings); tests
// use a fake.
type Embedder = history.Embedder

// HistorySearchConfig wires the history search tool. Embedder is required;
// at least one of Live and Archive must be set.
type HistorySearchConfig struct {
	Embedder Embedder
	// Live is the live (Redis) store of this stream's chat. Optional.
	Live history.LiveSearcher
	// Archive is the compacted (Postgres) store of past streams. Optional.
	Archive history.ArchiveSearcher
	// Results is the hit cap per store. Zero means DefaultHistoryResults.
	Results int
}

// HistorySearch searches this channel's chat history: live messages first,
// then archived summaries. It is read-only. The channel comes from the
// caller context (pedro.ChannelMetadataKey), never from model arguments.
type HistorySearch struct {
	embed      Embedder
	live       history.LiveSearcher
	archive    history.ArchiveSearcher
	results    int
	fieldRunes int
	totalRunes int
}

// NewHistorySearch binds the history_search template.
func NewHistorySearch(c *Catalog, cfg HistorySearchConfig) (pedro.SpecTool, error) {
	if cfg.Embedder == nil {
		return nil, errors.New("tools: history search needs an embedder")
	}
	if cfg.Live == nil && cfg.Archive == nil {
		return nil, errors.New("tools: history search needs a live or an archive store")
	}
	results := cfg.Results
	if results <= 0 {
		results = DefaultHistoryResults
	}
	return c.Bind(HistorySearchName, &HistorySearch{
		embed:      cfg.Embedder,
		live:       cfg.Live,
		archive:    cfg.Archive,
		results:    results,
		fieldRunes: DefaultHistoryFieldRunes,
		totalRunes: DefaultHistoryOutputRunes,
	})
}

type liveHit struct {
	User string `json:"user"`
	Text string `json:"text"`
	Time string `json:"time,omitempty"`
}

type archiveHit struct {
	Concept string `json:"concept"`
	Summary string `json:"summary"`
	Date    string `json:"date,omitempty"`
}

type historyOut struct {
	Live    []liveHit    `json:"live,omitempty"`
	Archive []archiveHit `json:"archive,omitempty"`
}

// Execute embeds args["query"] and searches this channel's stores. Any
// other argument, a "channel" included, is ignored.
func (h *HistorySearch) Execute(ctx context.Context, args map[string]any) (*aw.Result, error) {
	caller, _ := middleware.CallerFromContext(ctx)
	channel := caller.Metadata[pedro.ChannelMetadataKey]
	if channel == "" {
		return fail("no channel in the caller context"), nil
	}
	query := stringArg(args, "query")
	if query == "" {
		return fail("query is required"), nil
	}
	vec, err := h.embed.Embed(ctx, query)
	if err != nil {
		return fail(fmt.Sprintf("embed query: %v", err)), nil
	}

	var (
		out      historyOut
		used     int
		failures int
		stores   int
	)
	add := func(cost int) bool {
		if used+cost > h.totalRunes {
			return false
		}
		used += cost
		return true
	}
	if h.live != nil {
		stores++
		msgs, err := h.live.Search(ctx, channel, vec, h.results)
		if err != nil {
			failures++
		}
		for _, m := range msgs {
			hit := liveHit{User: ai.TruncateRunes(m.User, 64), Text: ai.TruncateRunes(m.Text, h.fieldRunes)}
			if !m.Time.IsZero() {
				hit.Time = m.Time.UTC().Format(time.RFC3339)
			}
			if !add(len([]rune(hit.User)) + len([]rune(hit.Text))) {
				break
			}
			out.Live = append(out.Live, hit)
		}
	}
	if h.archive != nil {
		stores++
		sums, err := h.archive.Search(ctx, channel, vec, h.results)
		if err != nil {
			failures++
		}
		for _, s := range sums {
			hit := archiveHit{Concept: string(s.ConceptID), Summary: ai.TruncateRunes(s.Text, h.fieldRunes)}
			if !s.CreatedAt.IsZero() {
				hit.Date = s.CreatedAt.UTC().Format(time.DateOnly)
			}
			if !add(len([]rune(hit.Concept)) + len([]rune(hit.Summary))) {
				break
			}
			out.Archive = append(out.Archive, hit)
		}
	}
	if failures == stores {
		return fail("history search failed"), nil
	}
	b, err := json.Marshal(out)
	if err != nil {
		return fail("encode history"), nil
	}
	return &aw.Result{Success: true, Output: string(b)}, nil
}

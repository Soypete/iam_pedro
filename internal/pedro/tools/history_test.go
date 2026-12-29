package tools

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/Soypete/twitch-llm-bot/internal/history"
	"github.com/Soypete/twitch-llm-bot/internal/pedro"
	"github.com/haikeilabs/agentware/go/middleware"
)

type fakeEmbedder struct {
	err   error
	texts []string
}

func (f *fakeEmbedder) Embed(_ context.Context, text string) ([]float32, error) {
	f.texts = append(f.texts, text)
	if f.err != nil {
		return nil, f.err
	}
	return []float32{1, 2, 3}, nil
}

type fakeLive struct {
	msgs     []history.Message
	err      error
	channels []string
	limits   []int
}

func (f *fakeLive) Search(_ context.Context, channel string, _ []float32, limit int) ([]history.Message, error) {
	f.channels = append(f.channels, channel)
	f.limits = append(f.limits, limit)
	return f.msgs, f.err
}

type fakeArchive struct {
	sums     []history.Summary
	err      error
	channels []string
}

func (f *fakeArchive) Search(_ context.Context, channel string, _ []float32, _ int) ([]history.Summary, error) {
	f.channels = append(f.channels, channel)
	return f.sums, f.err
}

func callerCtx(channel string) context.Context {
	return middleware.WithCallerContext(context.Background(), middleware.CallerContext{
		UserID:   "pedro",
		Metadata: map[string]string{pedro.ChannelMetadataKey: channel},
	})
}

func TestNewHistorySearch_requires(t *testing.T) {
	c := repoCatalog(t)
	if _, err := NewHistorySearch(c, HistorySearchConfig{Live: &fakeLive{}}); err == nil {
		t.Error("no embedder: error = nil")
	}
	if _, err := NewHistorySearch(c, HistorySearchConfig{Embedder: &fakeEmbedder{}}); err == nil {
		t.Error("no stores: error = nil")
	}
}

// The channel always comes from the caller context; a "channel" argument
// from the model is ignored.
func TestHistorySearch_channelCannotBeOverridden(t *testing.T) {
	live, archive := &fakeLive{}, &fakeArchive{}
	tool, err := NewHistorySearch(repoCatalog(t), HistorySearchConfig{Embedder: &fakeEmbedder{}, Live: live, Archive: archive})
	if err != nil {
		t.Fatalf("NewHistorySearch() error = %v", err)
	}
	args := map[string]any{"query": "what did we say about generics", "channel": "someoneelse"}
	res, err := tool.Execute(callerCtx("soypetetech"), args)
	if err != nil || !res.Success {
		t.Fatalf("Execute() = %+v, %v", res, err)
	}
	if len(live.channels) != 1 || live.channels[0] != "soypetetech" {
		t.Errorf("live searched %v, want [soypetetech]", live.channels)
	}
	if len(archive.channels) != 1 || archive.channels[0] != "soypetetech" {
		t.Errorf("archive searched %v, want [soypetetech]", archive.channels)
	}
}

func TestHistorySearch_Execute(t *testing.T) {
	when := time.Date(2026, 12, 1, 3, 0, 0, 0, time.UTC)
	long := strings.Repeat("y", DefaultHistoryFieldRunes*2)
	tests := []struct {
		name        string
		ctx         context.Context
		args        map[string]any
		embedErr    error
		live        *fakeLive
		archive     *fakeArchive
		wantOK      bool
		wantLive    int
		wantArchive int
	}{
		{
			name:    "live then archive",
			ctx:     callerCtx("soypetetech"),
			args:    map[string]any{"query": "generics"},
			live:    &fakeLive{msgs: []history.Message{{User: "viewer", Text: "generics are neat", Time: when}}},
			archive: &fakeArchive{sums: []history.Summary{{ConceptID: "sw:Go", Text: long, CreatedAt: when}}},
			wantOK:  true, wantLive: 1, wantArchive: 1,
		},
		{
			name:    "one store failing still returns the other",
			ctx:     callerCtx("soypetetech"),
			args:    map[string]any{"query": "generics"},
			live:    &fakeLive{err: errors.New("redis down")},
			archive: &fakeArchive{sums: []history.Summary{{ConceptID: "sw:Go", Text: "summary"}}},
			wantOK:  true, wantArchive: 1,
		},
		{
			name:    "every store failing fails",
			ctx:     callerCtx("soypetetech"),
			args:    map[string]any{"query": "generics"},
			live:    &fakeLive{err: errors.New("redis down")},
			archive: &fakeArchive{err: errors.New("pg down")},
		},
		{name: "archive only", ctx: callerCtx("soypetetech"), args: map[string]any{"query": "x"}, archive: &fakeArchive{}, wantOK: true},
		{name: "no channel in caller", ctx: context.Background(), args: map[string]any{"query": "x"}, live: &fakeLive{}},
		{name: "empty query", ctx: callerCtx("soypetetech"), args: map[string]any{"query": " "}, live: &fakeLive{}},
		{name: "embed error", ctx: callerCtx("soypetetech"), args: map[string]any{"query": "x"}, embedErr: errors.New("no embeddings"), live: &fakeLive{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := HistorySearchConfig{Embedder: &fakeEmbedder{err: tt.embedErr}}
			if tt.live != nil {
				cfg.Live = tt.live
			}
			if tt.archive != nil {
				cfg.Archive = tt.archive
			}
			tool, err := NewHistorySearch(repoCatalog(t), cfg)
			if err != nil {
				t.Fatalf("NewHistorySearch() error = %v", err)
			}
			res, err := tool.Execute(tt.ctx, tt.args)
			if err != nil {
				t.Fatalf("Execute() error = %v", err)
			}
			if res.Success != tt.wantOK {
				t.Fatalf("Success = %v, want %v (%+v)", res.Success, tt.wantOK, res)
			}
			if !tt.wantOK {
				return
			}
			var out historyOut
			if err := json.Unmarshal([]byte(res.Output), &out); err != nil {
				t.Fatalf("output is not JSON: %v", err)
			}
			if len(out.Live) != tt.wantLive || len(out.Archive) != tt.wantArchive {
				t.Fatalf("hits = %d live, %d archive; want %d, %d", len(out.Live), len(out.Archive), tt.wantLive, tt.wantArchive)
			}
			for _, a := range out.Archive {
				if n := len([]rune(a.Summary)); n > DefaultHistoryFieldRunes {
					t.Errorf("summary is %d runes, cap %d", n, DefaultHistoryFieldRunes)
				}
			}
			if tt.live != nil && len(tt.live.limits) == 1 && tt.live.limits[0] != DefaultHistoryResults {
				t.Errorf("live limit = %d, want %d", tt.live.limits[0], DefaultHistoryResults)
			}
		})
	}
}

func TestHistorySearch_totalCap(t *testing.T) {
	var msgs []history.Message
	for range 50 {
		msgs = append(msgs, history.Message{User: "u", Text: strings.Repeat("z", DefaultHistoryFieldRunes)})
	}
	tool, err := NewHistorySearch(repoCatalog(t), HistorySearchConfig{Embedder: &fakeEmbedder{}, Live: &fakeLive{msgs: msgs}, Results: 50})
	if err != nil {
		t.Fatalf("NewHistorySearch() error = %v", err)
	}
	res, _ := tool.Execute(callerCtx("soypetetech"), map[string]any{"query": "x"})
	var out historyOut
	if err := json.Unmarshal([]byte(res.Output), &out); err != nil {
		t.Fatal(err)
	}
	used := 0
	for _, h := range out.Live {
		used += len([]rune(h.User)) + len([]rune(h.Text))
	}
	if used > DefaultHistoryOutputRunes || len(out.Live) == 50 {
		t.Errorf("returned %d hits, %d runes; cap %d", len(out.Live), used, DefaultHistoryOutputRunes)
	}
}

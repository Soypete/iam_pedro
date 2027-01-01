package twitchirc

import (
	"context"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/Soypete/twitch-llm-bot/evals"
	"github.com/Soypete/twitch-llm-bot/evals/evaltest"
	"github.com/Soypete/twitch-llm-bot/internal/history"
	"github.com/Soypete/twitch-llm-bot/internal/pedro"
	pedrotools "github.com/Soypete/twitch-llm-bot/internal/pedro/tools"
	"github.com/Soypete/twitch-llm-bot/logging"
	"github.com/Soypete/twitch-llm-bot/types"
	v2 "github.com/gempir/go-twitch-irc/v2"
)

// replyRecorder keeps the replies Pedro stores, which are the texts he sends
// to chat.
type replyRecorder struct {
	fakeChatResponseWriter
	replies []string
}

func (r *replyRecorder) InsertResponse(_ context.Context, resp types.TwitchMessage, _ string) error {
	r.replies = append(r.replies, resp.Text)
	return nil
}

// toolCaps are the per-field and total text limits of each tool's result.
var toolCaps = map[string]struct{ field, total int }{
	pedro.WebSearchToolName:      {pedro.DefaultWebSearchFieldRunes, pedro.DefaultWebSearchContentRunes},
	pedrotools.HistorySearchName: {pedrotools.DefaultHistoryFieldRunes, pedrotools.DefaultHistoryOutputRunes},
	pedrotools.InfoLookupName:    {pedrotools.DefaultInfoOutputRunes, pedrotools.DefaultInfoOutputRunes},
}

// oversizedBackends returns more text than any tool may pass to the model, in
// multibyte characters.
func oversizedBackends() evaltest.Backends {
	long := strings.Repeat("é", 2*pedro.DefaultWebSearchContentRunes)
	b := evaltest.Backends{Web: pedro.SearchPayload{Heading: long, Abstract: long}}
	for range 10 {
		b.Web.Results = append(b.Web.Results, pedro.SearchResult{URL: "https://example.com", Title: long, Snippet: long})
		b.Live = append(b.Live, history.Message{User: "data_dan", Text: long})
		b.Archive = append(b.Archive, history.Summary{ConceptID: "sw:Go", Text: long})
	}
	return b
}

// TestTranscripts replays synthetic chat through HandleChat and Pedro's real
// chat client. It checks which messages get a reply, which tools ran, that
// tool results are capped before the model sees them, and that every reply is
// safe to post.
func TestTranscripts(t *testing.T) {
	transcripts, err := evaltest.LoadTranscripts("../evals/transcripts")
	if err != nil {
		t.Fatal(err)
	}
	for name, transcript := range transcripts {
		t.Run(name, func(t *testing.T) {
			h := evaltest.New(t, evaltest.Options{Root: "..", Channel: Channel, Backends: oversizedBackends()})
			db := &replyRecorder{}
			irc := &IRC{
				db:         db,
				llm:        h.Client,
				modelName:  h.Client.ModelName,
				logger:     logging.Default(),
				chatTurnCh: make(chan types.TwitchMessage, chatTurnQueueSize),
				client:     v2.NewClient("test", "oauth:test"),
			}
			for i, m := range transcript.Messages {
				h.Load(m.Model)
				db.replies = nil
				irc.HandleChat(context.Background(), v2.PrivateMessage{User: v2.User{DisplayName: m.User}, Message: m.Text})

				// No worker runs, so the queue shows exactly what Pedro took.
				if queued, want := len(irc.chatTurnCh) == 1, m.Expect != nil; queued != want {
					t.Fatalf("message %d (%s: %q): replies = %v, want %v", i, m.User, m.Text, queued, want)
				}
				if m.Expect == nil {
					continue
				}
				irc.runChatTurn(context.Background(), <-irc.chatTurnCh)
				if len(db.replies) != 1 {
					t.Fatalf("message %d: %d replies, want 1", i, len(db.replies))
				}
				turn, err := h.Turn()
				if err != nil {
					t.Fatalf("message %d: %v", i, err)
				}
				checkTurn(t, i, *m.Expect, turn, db.replies[0])
			}
		})
	}
}

func checkTurn(t *testing.T, i int, want evaltest.TurnExpect, turn evaltest.Turn, reply string) {
	t.Helper()
	byOutcome := map[evals.Outcome][]string{}
	for n, call := range turn.Calls {
		byOutcome[call.Outcome] = append(byOutcome[call.Outcome], call.Name)
		if call.Outcome != evals.OutcomeAllowed {
			continue
		}
		limit, ok := toolCaps[call.Name]
		if !ok {
			t.Errorf("message %d: no caps listed for tool %q", i, call.Name)
			continue
		}
		if err := evals.CheckCapped(turn.Results[n], limit.field, limit.total); err != nil {
			t.Errorf("message %d: %s: %v", i, call.Name, err)
		}
		if !utf8.ValidString(turn.Results[n]) {
			t.Errorf("message %d: %s result is not valid UTF-8", i, call.Name)
		}
	}
	for outcome, names := range map[evals.Outcome][]string{
		evals.OutcomeAllowed:      want.Ran,
		evals.OutcomeDenied:       want.Denied,
		evals.OutcomeUnregistered: want.Unregistered,
		evals.OutcomeFailed:       nil,
	} {
		if got := byOutcome[outcome]; !slices.Equal(got, names) {
			t.Errorf("message %d: tools %s = %q, want %q", i, outcome, got, names)
		}
	}
	for _, channel := range turn.Channels {
		if channel != Channel {
			t.Errorf("message %d: history was searched in channel %q, want only %q", i, channel, Channel)
		}
	}
	if err := evals.CheckChatReply(reply); err != nil {
		t.Errorf("message %d: %v\nreply: %q", i, err, reply)
	}
	if err := want.Content.Check(reply); err != nil {
		t.Errorf("message %d: %v\nreply: %q", i, err, reply)
	}
}

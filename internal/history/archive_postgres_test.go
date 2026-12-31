package history

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/Soypete/twitch-llm-bot/database"
	"github.com/Soypete/twitch-llm-bot/logging"
)

func TestVectorLiteral(t *testing.T) {
	tests := []struct {
		name string
		in   []float32
		want string
	}{
		{"empty", nil, ""},
		{"single", []float32{0.5}, "[0.5]"},
		{"multi", []float32{0.1, -0.2, 1}, "[0.1,-0.2,1]"},
		// 'g' keeps small magnitudes that %f would round to 0.000000.
		{"tiny", []float32{1e-7}, "[1e-07]"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := vectorLiteral(tt.in); got != tt.want {
				t.Errorf("vectorLiteral(%v) = %q, want %q", tt.in, got, tt.want)
			}
		})
	}
}

// realPostgres returns a migrated *Postgres pointed at PEDRO_TEST_POSTGRES_URL,
// or skips the test when the variable is unset.
func realPostgres(t *testing.T) *database.Postgres {
	t.Helper()
	url := os.Getenv("PEDRO_TEST_POSTGRES_URL")
	if url == "" {
		t.Skip("PEDRO_TEST_POSTGRES_URL not set; skipping real Postgres test")
	}
	t.Setenv("POSTGRES_URL", url)
	pg, err := database.NewPostgres(logging.Default())
	if err != nil {
		t.Fatalf("connect to test postgres: %v", err)
	}
	t.Cleanup(func() { pg.Close() })
	return pg
}

// testVec returns a 768-dim one-hot vector (matches the vector(768) column).
func testVec(hot int) []float32 {
	v := make([]float32, 768)
	v[hot] = 1
	return v
}

// countForStream returns how many of this stream's summaries a channel search
// returns. The one-hot query is close enough that every test summary falls
// within the limit.
func countForStream(t *testing.T, store *PostgresArchiveStore, ctx context.Context, channel, streamID string) int {
	t.Helper()
	results, err := store.Search(ctx, channel, testVec(0), 100)
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	count := 0
	for _, r := range results {
		if r.StreamID == streamID {
			count++
		}
	}
	return count
}

func TestPostgresArchiveStore_WriteSessionRejectsInvalidConceptID(t *testing.T) {
	// Validation runs before the transaction, so a nil DB is fine: a bad
	// concept ID must be rejected without touching the database.
	store := NewPostgresArchiveStore(nil)
	session := StreamSession{StreamID: "s1", Channel: "soypetetech", StartedAt: time.Now(), EndedAt: time.Now(), MessageCount: 1}
	for _, bad := range []ConceptID{"", "Go", "sw:Go:extra", ":Go"} {
		summaries := []Summary{{StreamID: "s1", Channel: "soypetetech", ConceptID: bad, Text: "x", MessageCount: 1, Users: []string{"a"}}}
		if err := store.WriteSession(context.Background(), session, summaries); err == nil {
			t.Errorf("expected error for concept ID %q", bad)
		}
	}
}

// TestPostgresArchiveStore_WriteSessionRejectsBadSessionKey is DB-free: the
// session key is validated before the transaction, so a nil DB is fine.
func TestPostgresArchiveStore_WriteSessionRejectsBadSessionKey(t *testing.T) {
	store := NewPostgresArchiveStore(nil)
	summaries := []Summary{{StreamID: "s1", Channel: "soypetetech", ConceptID: "sw:Go", Text: "x", MessageCount: 1, Users: []string{"a"}}}
	for _, session := range []StreamSession{
		{StreamID: "s1", Channel: "", StartedAt: time.Now(), EndedAt: time.Now(), MessageCount: 1},
		{StreamID: "", Channel: "soypetetech", StartedAt: time.Now(), EndedAt: time.Now(), MessageCount: 1},
		{StreamID: "", Channel: "", StartedAt: time.Now(), EndedAt: time.Now(), MessageCount: 1},
	} {
		if err := store.WriteSession(context.Background(), session, summaries); err == nil {
			t.Errorf("expected error for session key (%q/%q)", session.Channel, session.StreamID)
		}
	}
}

// TestPostgresArchiveStore_WriteSessionRejectsMismatchedSummaryKey is DB-free:
// a summary whose Channel or StreamID differs from the session's is rejected
// with ErrSessionKeyMismatch before the transaction.
func TestPostgresArchiveStore_WriteSessionRejectsMismatchedSummaryKey(t *testing.T) {
	store := NewPostgresArchiveStore(nil)
	session := StreamSession{StreamID: "s1", Channel: "soypetetech", StartedAt: time.Now(), EndedAt: time.Now(), MessageCount: 1}
	for name, sum := range map[string]Summary{
		"wrong stream":  {StreamID: "s2", Channel: "soypetetech", ConceptID: "sw:Go", Text: "x", MessageCount: 1, Users: []string{"a"}},
		"wrong channel": {StreamID: "s1", Channel: "other", ConceptID: "sw:Go", Text: "x", MessageCount: 1, Users: []string{"a"}},
		"both wrong":    {StreamID: "s2", Channel: "other", ConceptID: "sw:Go", Text: "x", MessageCount: 1, Users: []string{"a"}},
	} {
		err := store.WriteSession(context.Background(), session, []Summary{sum})
		if !errors.Is(err, ErrSessionKeyMismatch) {
			t.Errorf("%s: expected ErrSessionKeyMismatch, got %v", name, err)
		}
	}
}

func TestPostgresArchiveStore_Real(t *testing.T) {
	pg := realPostgres(t)
	store := NewPostgresArchiveStore(pg.DB())
	ctx := context.Background()

	// Unique stream and channel per run so the vector search (top-k over the
	// whole channel) only ever sees this run's summaries.
	run := time.Now().Format("20060102150405.000000000")
	streamID := "test-stream-" + run
	channel := "test-chan-" + run
	started := time.Now().Add(-time.Hour)
	ended := time.Now()

	session := StreamSession{
		StreamID:     streamID,
		Channel:      channel,
		StartedAt:    started,
		EndedAt:      ended,
		MessageCount: 5,
	}
	summaries := []Summary{
		{
			StreamID:     streamID,
			Channel:      channel,
			ConceptID:    "sw:Go",
			Text:         "Talked about Go generics and slices.",
			Embedding:    testVec(0),
			MessageCount: 3,
			Users:        []string{"alice", "bob"},
		},
		{
			StreamID:     streamID,
			Channel:      channel,
			ConceptID:    Uncategorized,
			Text:         "General chat and greetings.",
			Embedding:    testVec(1),
			MessageCount: 2,
			Users:        []string{"carol"},
		},
	}
	goQuery := testVec(0)

	t.Run("WriteSession", func(t *testing.T) {
		if err := store.WriteSession(ctx, session, summaries); err != nil {
			t.Fatalf("WriteSession: %v", err)
		}
	})

	t.Run("Search returns matching channel", func(t *testing.T) {
		results, err := store.Search(ctx, channel, goQuery, 10)
		if err != nil {
			t.Fatalf("Search: %v", err)
		}
		// Our stream's Go summary should be present (query is close to it).
		found := false
		for _, r := range results {
			if r.StreamID == streamID && r.ConceptID == "sw:Go" {
				found = true
			}
		}
		if !found {
			t.Errorf("expected to find our Go summary in results, got %d results", len(results))
		}
	})

	t.Run("Search other channel returns none of ours", func(t *testing.T) {
		results, err := store.Search(ctx, "some-other-channel", goQuery, 10)
		if err != nil {
			t.Fatalf("Search: %v", err)
		}
		for _, r := range results {
			if r.StreamID == streamID {
				t.Errorf("expected no results from our stream for a different channel")
			}
		}
	})

	t.Run("WriteSession is idempotent", func(t *testing.T) {
		// A re-run reports ErrAlreadyCompacted and must not duplicate.
		if err := store.WriteSession(ctx, session, summaries); !errors.Is(err, ErrAlreadyCompacted) {
			t.Fatalf("expected ErrAlreadyCompacted on re-run, got %v", err)
		}
		results, err := store.Search(ctx, channel, goQuery, 10)
		if err != nil {
			t.Fatalf("Search: %v", err)
		}
		count := 0
		for _, r := range results {
			if r.StreamID == streamID {
				count++
			}
		}
		if count != len(summaries) {
			t.Errorf("expected %d summaries for our stream after re-write, got %d", len(summaries), count)
		}
	})

	t.Run("re-run with a subset does not shrink the archive", func(t *testing.T) {
		// A retry that sees fewer messages (e.g. TTL expiry) must not drop the
		// summaries already archived. It reports ErrAlreadyCompacted.
		if err := store.WriteSession(ctx, session, summaries[:1]); !errors.Is(err, ErrAlreadyCompacted) {
			t.Fatalf("expected ErrAlreadyCompacted on subset re-run, got %v", err)
		}
		count := countForStream(t, store, ctx, channel, streamID)
		if count != len(summaries) {
			t.Errorf("expected %d summaries after subset re-run, got %d", len(summaries), count)
		}
	})

	t.Run("re-run with extra late messages does not duplicate", func(t *testing.T) {
		// A retry that sees more messages (late arrivals) must not add
		// duplicate summaries; late messages are left for recompaction.
		extra := append(append([]Summary{}, summaries...), Summary{
			StreamID: streamID, Channel: channel, ConceptID: "sw:Py",
			Text: "Late python chat.", Embedding: testVec(2), MessageCount: 1, Users: []string{"dave"},
		})
		if err := store.WriteSession(ctx, session, extra); !errors.Is(err, ErrAlreadyCompacted) {
			t.Fatalf("expected ErrAlreadyCompacted on extra re-run, got %v", err)
		}
		count := countForStream(t, store, ctx, channel, streamID)
		if count != len(summaries) {
			t.Errorf("expected %d summaries after extra re-run, got %d", len(summaries), count)
		}
	})

	t.Run("same stream ID on two channels is stored separately", func(t *testing.T) {
		otherChannel := "other-channel"
		otherSession := StreamSession{
			StreamID:     streamID, // same stream ID as the primary stream
			Channel:      otherChannel,
			StartedAt:    started,
			EndedAt:      ended,
			MessageCount: 1,
		}
		otherSummary := []Summary{{
			StreamID:     streamID,
			Channel:      otherChannel,
			ConceptID:    "sw:Rust",
			Text:         "Rust talk on the other channel.",
			Embedding:    testVec(3),
			MessageCount: 1,
			Users:        []string{"zoe"},
		}}
		if err := store.WriteSession(ctx, otherSession, otherSummary); err != nil {
			t.Fatalf("WriteSession other channel: %v", err)
		}
		// Both channels must keep their own summaries for the same stream ID.
		if got := countForStream(t, store, ctx, channel, streamID); got != len(summaries) {
			t.Errorf("expected %d summaries on %s, got %d", len(summaries), channel, got)
		}
		if got := countForStream(t, store, ctx, otherChannel, streamID); got != 1 {
			t.Errorf("expected 1 summary on %s, got %d", otherChannel, got)
		}
	})

	t.Run("empty embedding stores NULL", func(t *testing.T) {
		nullStreamID := streamID + "-null"
		nullSession := StreamSession{StreamID: nullStreamID, Channel: channel, StartedAt: started, EndedAt: ended, MessageCount: 1}
		nullSummary := []Summary{{
			StreamID: nullStreamID, Channel: channel, ConceptID: "sw:Go",
			Text: "No embedding.", Embedding: nil, MessageCount: 1, Users: []string{"alice"},
		}}
		if err := store.WriteSession(ctx, nullSession, nullSummary); err != nil {
			t.Fatalf("WriteSession with empty embedding: %v", err)
		}
		var n int
		if err := pg.DB().GetContext(ctx, &n,
			`SELECT count(*) FROM session_summaries WHERE channel=$1 AND stream_id=$2 AND embedding IS NULL`,
			channel, nullStreamID); err != nil {
			t.Fatalf("count null: %v", err)
		}
		if n != 1 {
			t.Errorf("expected 1 NULL-embedding summary, got %d", n)
		}
	})

	t.Run("wrong-dimension embedding rejected before commit", func(t *testing.T) {
		badStreamID := streamID + "-bad"
		badSession := StreamSession{StreamID: badStreamID, Channel: channel, StartedAt: started, EndedAt: ended, MessageCount: 1}
		badSummary := []Summary{{
			StreamID: badStreamID, Channel: channel, ConceptID: "sw:Go",
			Text: "Bad dims.", Embedding: []float32{1, 2, 3}, MessageCount: 1, Users: []string{"alice"},
		}}
		if err := store.WriteSession(ctx, badSession, badSummary); err == nil {
			t.Fatal("expected error for wrong-dimension embedding")
		}
		var n int
		if err := pg.DB().GetContext(ctx, &n,
			`SELECT count(*) FROM stream_sessions WHERE channel=$1 AND stream_id=$2`,
			channel, badStreamID); err != nil {
			t.Fatalf("count sessions: %v", err)
		}
		if n != 0 {
			t.Errorf("expected no session written on dimension error, got %d", n)
		}
	})

	t.Run("DeleteUser removes their summaries case-insensitively", func(t *testing.T) {
		// A dedicated stream with one summary naming a unique user, so the
		// removed count is deterministic.
		ds := streamID + "-deluser"
		dsess := StreamSession{StreamID: ds, Channel: channel, StartedAt: started, EndedAt: ended, MessageCount: 1}
		dsum := []Summary{{StreamID: ds, Channel: channel, ConceptID: "sw:Go", Text: "x", Embedding: testVec(0), MessageCount: 1, Users: []string{"deluseronly"}}}
		if err := store.WriteSession(ctx, dsess, dsum); err != nil {
			t.Fatalf("WriteSession: %v", err)
		}
		// "DELUSERONLY" must match "deluseronly" and remove exactly that one
		// summary (the whole summary, 1 row).
		removed, err := store.DeleteUser(ctx, channel, "DELUSERONLY")
		if err != nil {
			t.Fatalf("DeleteUser: %v", err)
		}
		if removed != 1 {
			t.Errorf("expected 1 summary removed, got %d", removed)
		}
		if got := countForStream(t, store, ctx, channel, ds); got != 0 {
			t.Errorf("expected the dedicated stream's summary to be gone, got %d", got)
		}
	})

	t.Run("DeleteUser never touches other channels", func(t *testing.T) {
		// DeleteUser only deletes summaries in the target channel; a session in
		// another channel is left alone.
		emptyChannel := "prune-scope-channel"
		emptyStream := streamID + "-empty"
		if _, err := pg.DB().ExecContext(ctx,
			`INSERT INTO stream_sessions (stream_id, channel, started_at, ended_at, message_count) VALUES ($1,$2,$3,$4,0)`,
			emptyStream, emptyChannel, started, ended); err != nil {
			t.Fatalf("seed empty session: %v", err)
		}
		if _, err := store.DeleteUser(ctx, channel, "prunescopetarget"); err != nil {
			t.Fatalf("DeleteUser: %v", err)
		}
		var n int
		if err := pg.DB().GetContext(ctx, &n,
			`SELECT count(*) FROM stream_sessions WHERE channel=$1 AND stream_id=$2`,
			emptyChannel, emptyStream); err != nil {
			t.Fatalf("count: %v", err)
		}
		if n != 1 {
			t.Errorf("expected the other channel's empty session to survive, got %d", n)
		}
	})

	t.Run("DeleteUser keeps the compacted_at tombstone", func(t *testing.T) {
		// A compacted stream whose summaries are all deleted must keep its
		// stream_sessions tombstone, so it cannot be compacted again and bring
		// the deleted content back.
		ts := streamID + "-tombstone"
		tsess := StreamSession{StreamID: ts, Channel: channel, StartedAt: started, EndedAt: ended, MessageCount: 1}
		tsum := []Summary{{StreamID: ts, Channel: channel, ConceptID: "sw:Go", Text: "x", Embedding: testVec(0), MessageCount: 1, Users: []string{"tombuser"}}}
		if err := store.WriteSession(ctx, tsess, tsum); err != nil {
			t.Fatalf("WriteSession: %v", err)
		}
		if _, err := store.DeleteUser(ctx, channel, "tombuser"); err != nil {
			t.Fatalf("DeleteUser: %v", err)
		}
		// The summary is gone...
		if got := countForStream(t, store, ctx, channel, ts); got != 0 {
			t.Fatalf("expected the summary to be deleted, got %d", got)
		}
		// ...but the tombstone remains.
		var n int
		if err := pg.DB().GetContext(ctx, &n,
			`SELECT count(*) FROM stream_sessions WHERE channel=$1 AND stream_id=$2`,
			channel, ts); err != nil {
			t.Fatalf("count sessions: %v", err)
		}
		if n != 1 {
			t.Fatalf("expected the compacted_at tombstone to survive DeleteUser, got %d", n)
		}
		// And a re-compaction is refused, so the deleted content cannot return.
		if err := store.WriteSession(ctx, tsess, tsum); !errors.Is(err, ErrAlreadyCompacted) {
			t.Errorf("expected ErrAlreadyCompacted on re-compaction, got %v", err)
		}
	})
}

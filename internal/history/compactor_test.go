package history

import (
	"context"
	"errors"
	"testing"
	"time"
)

type fakeLive struct {
	messages    map[string][]Message
	removeCalls int
	removedIDs  map[string][]string
	streamErr   error
	removeErr   error
}

func newFakeLive() *fakeLive {
	return &fakeLive{messages: make(map[string][]Message), removedIDs: make(map[string][]string)}
}

func liveKey(channel, streamID string) string { return channel + "|" + streamID }

func (f *fakeLive) Add(_ context.Context, msg Message) error {
	f.messages[liveKey(msg.Channel, msg.StreamID)] = append(f.messages[liveKey(msg.Channel, msg.StreamID)], msg)
	return nil
}
func (f *fakeLive) Search(_ context.Context, _ string, _ []float32, _ int) ([]Message, error) {
	return nil, nil
}
func (f *fakeLive) StreamMessages(_ context.Context, channel, streamID string) ([]Message, error) {
	if f.streamErr != nil {
		return nil, f.streamErr
	}
	return f.messages[liveKey(channel, streamID)], nil
}
func (f *fakeLive) RemoveMessages(_ context.Context, channel, streamID string, ids []string) error {
	if f.removeErr != nil {
		return f.removeErr
	}
	f.removeCalls++
	key := liveKey(channel, streamID)
	f.removedIDs[key] = append(f.removedIDs[key], ids...)
	keep := make([]Message, 0, len(f.messages[key]))
	for _, m := range f.messages[key] {
		if !sliceContains(ids, m.ID) {
			keep = append(keep, m)
		}
	}
	f.messages[key] = keep
	return nil
}
func (f *fakeLive) DeleteUser(_ context.Context, _ string, _ string) (int, error) { return 0, nil }

func sliceContains(ss []string, s string) bool {
	for _, x := range ss {
		if x == s {
			return true
		}
	}
	return false
}

type fakeArchive struct {
	written  []Summary
	sessions []StreamSession
	writeErr error
}

func (f *fakeArchive) WriteSession(_ context.Context, session StreamSession, summaries []Summary) error {
	if f.writeErr != nil {
		return f.writeErr
	}
	f.sessions = append(f.sessions, session)
	f.written = append(f.written, summaries...)
	return nil
}
func (f *fakeArchive) Search(_ context.Context, _ string, _ []float32, _ int) ([]Summary, error) {
	return nil, nil
}
func (f *fakeArchive) DeleteUser(_ context.Context, _ string, _ string) (int, error) { return 0, nil }

// compactedArchive models the "compacted at most once" contract: the first
// WriteSession records the summaries and marks the stream compacted; any later
// WriteSession returns ErrAlreadyCompacted so a re-run cannot shrink or
// duplicate the archive, and the Compactor knows not to clear live data.
type compactedArchive struct {
	compacted bool
	summaries []Summary
	sessions  []StreamSession
}

func (f *compactedArchive) WriteSession(_ context.Context, session StreamSession, summaries []Summary) error {
	if f.compacted {
		return ErrAlreadyCompacted
	}
	f.compacted = true
	f.sessions = append(f.sessions, session)
	f.summaries = append(f.summaries, summaries...)
	return nil
}
func (f *compactedArchive) Search(_ context.Context, _ string, _ []float32, _ int) ([]Summary, error) {
	return nil, nil
}
func (f *compactedArchive) DeleteUser(_ context.Context, _ string, _ string) (int, error) {
	return 0, nil
}

// flakyLive wraps fakeLive and makes the first RemoveMessages call fail, to
// model a commit that succeeds but whose live clear fails.
type flakyLive struct {
	*fakeLive
	failFirst bool
}

func (f *flakyLive) RemoveMessages(ctx context.Context, channel, streamID string, ids []string) error {
	if f.failFirst {
		f.failFirst = false
		return errors.New("clear failed")
	}
	return f.fakeLive.RemoveMessages(ctx, channel, streamID, ids)
}

type fakeSummarizer struct {
	text  string
	err   error
	calls int
}

func (f *fakeSummarizer) Summarize(_ context.Context, _ ConceptID, _ []Message) (string, error) {
	f.calls++
	if f.err != nil {
		return "", f.err
	}
	return f.text, nil
}

type fakeEmbedder struct {
	vec []float32
	err error
}

func (f *fakeEmbedder) Embed(_ context.Context, _ string) ([]float32, error) {
	if f.err != nil {
		return nil, f.err
	}
	return f.vec, nil
}

func compactFixture() (*fakeLive, *fakeArchive, *fakeSummarizer, *fakeEmbedder, *Compactor) {
	live := newFakeLive()
	archive := &fakeArchive{}
	sum := &fakeSummarizer{text: "a summary"}
	emb := &fakeEmbedder{vec: []float32{1, 0, 0}}
	c := NewCompactor(live, archive, sum, emb)
	return live, archive, sum, emb, c
}

func sampleMessages() []Message {
	base := time.Now()
	return []Message{
		{ID: "1", Channel: "soypetetech", StreamID: "s1", User: "alice", Text: "go generics", Concepts: []ConceptID{"sw:Go"}, Time: base.Add(-2 * time.Minute)},
		{ID: "2", Channel: "soypetetech", StreamID: "s1", User: "bob", Text: "go and rust", Concepts: []ConceptID{"sw:Go", "sw:Rust"}, Time: base.Add(-1 * time.Minute)},
		{ID: "3", Channel: "soypetetech", StreamID: "s1", User: "carol", Text: "hello everyone", Concepts: nil, Time: base},
	}
}

func TestCompactor_Success(t *testing.T) {
	live, archive, sum, _, c := compactFixture()
	ctx := context.Background()
	for _, m := range sampleMessages() {
		if err := live.Add(ctx, m); err != nil {
			t.Fatalf("add: %v", err)
		}
	}

	if err := c.Compact(ctx, "soypetetech", "s1"); err != nil {
		t.Fatalf("Compact: %v", err)
	}

	if len(archive.written) != 3 {
		t.Fatalf("expected 3 summaries (Go, Rust, Uncategorized), got %d", len(archive.written))
	}
	// Sorted by concept ID: "pedro:Uncategorized" sorts before "sw:*".
	if archive.written[0].ConceptID != Uncategorized {
		t.Errorf("expected first summary to be Uncategorized, got %q", archive.written[0].ConceptID)
	}
	if len(archive.sessions) != 1 || archive.sessions[0].MessageCount != 3 {
		t.Errorf("expected one session with 3 messages, got %+v", archive.sessions)
	}
	if live.removeCalls != 1 {
		t.Errorf("expected live stream removed once, got %d", live.removeCalls)
	}
	if got, _ := live.StreamMessages(ctx, "soypetetech", "s1"); len(got) != 0 {
		t.Errorf("expected live messages cleared, got %d", len(got))
	}
	if sum.calls != 3 {
		t.Errorf("expected 3 summarize calls, got %d", sum.calls)
	}
	// Go group has 2 messages (alice + bob), Rust has 1 (bob).
	for _, s := range archive.written {
		switch s.ConceptID {
		case "sw:Go":
			if s.MessageCount != 2 {
				t.Errorf("Go group: expected 2 messages, got %d", s.MessageCount)
			}
		case "sw:Rust":
			if s.MessageCount != 1 {
				t.Errorf("Rust group: expected 1 message, got %d", s.MessageCount)
			}
		}
	}
}

// lateSummarizer adds a new live message as a side effect of summarizing,
// modeling a chat message that arrives while the Compactor is working.
type lateSummarizer struct {
	live *fakeLive
	text string
}

func (f *lateSummarizer) Summarize(ctx context.Context, _ ConceptID, _ []Message) (string, error) {
	_ = f.live.Add(ctx, Message{
		ID: "late", Channel: "soypetetech", StreamID: "s1", User: "dave",
		Text: "late arrival", Concepts: []ConceptID{"sw:Go"}, Time: time.Now(),
	})
	return f.text, nil
}

func TestCompactor_AddDuringSummarizeSurvives(t *testing.T) {
	live := newFakeLive()
	archive := &fakeArchive{}
	sum := &lateSummarizer{live: live, text: "a summary"}
	emb := &fakeEmbedder{vec: []float32{1, 0, 0}}
	c := NewCompactor(live, archive, sum, emb)
	ctx := context.Background()

	if err := live.Add(ctx, Message{
		ID: "1", Channel: "soypetetech", StreamID: "s1", User: "alice",
		Text: "go generics", Concepts: []ConceptID{"sw:Go"}, Time: time.Now(),
	}); err != nil {
		t.Fatalf("add: %v", err)
	}

	if err := c.Compact(ctx, "soypetetech", "s1"); err != nil {
		t.Fatalf("Compact: %v", err)
	}

	// The snapshot message is compacted away; the message added mid-summarize
	// was not in the snapshot and must survive.
	got, err := live.StreamMessages(ctx, "soypetetech", "s1")
	if err != nil {
		t.Fatalf("StreamMessages: %v", err)
	}
	if len(got) != 1 || got[0].ID != "late" {
		t.Errorf("expected only the late message to survive, got %+v", got)
	}
}

func TestCompactor_SummarizerFailure(t *testing.T) {
	live, archive, sum, _, c := compactFixture()
	sum.err = errors.New("summarizer down")
	ctx := context.Background()
	for _, m := range sampleMessages() {
		_ = live.Add(ctx, m)
	}

	if err := c.Compact(ctx, "soypetetech", "s1"); err == nil {
		t.Fatal("expected error on summarizer failure")
	}
	if len(archive.written) != 0 {
		t.Errorf("expected nothing written on summarizer failure, got %d", len(archive.written))
	}
	if live.removeCalls != 0 {
		t.Errorf("expected live untouched on summarizer failure, got %d removes", live.removeCalls)
	}
	if got, _ := live.StreamMessages(ctx, "soypetetech", "s1"); len(got) != 3 {
		t.Errorf("expected live messages intact, got %d", len(got))
	}
}

func TestCompactor_CommitFailure(t *testing.T) {
	live, archive, _, _, c := compactFixture()
	archive.writeErr = errors.New("commit failed")
	ctx := context.Background()
	for _, m := range sampleMessages() {
		_ = live.Add(ctx, m)
	}

	if err := c.Compact(ctx, "soypetetech", "s1"); err == nil {
		t.Fatal("expected error on commit failure")
	}
	if live.removeCalls != 0 {
		t.Errorf("expected live untouched on commit failure, got %d removes", live.removeCalls)
	}
	if got, _ := live.StreamMessages(ctx, "soypetetech", "s1"); len(got) != 3 {
		t.Errorf("expected live messages intact, got %d", len(got))
	}
}

func TestCompactor_ClearFailureRetryFinishesClear(t *testing.T) {
	base := newFakeLive()
	live := &flakyLive{fakeLive: base, failFirst: true}
	archive := &compactedArchive{}
	sum := &fakeSummarizer{text: "a summary"}
	emb := &fakeEmbedder{vec: []float32{1, 0, 0}}
	c := NewCompactor(live, archive, sum, emb)
	ctx := context.Background()

	for _, m := range sampleMessages() {
		_ = live.Add(ctx, m)
	}

	// First run: archive commits, live clear fails. The error carries the
	// archived IDs so a retry can clear exactly those.
	err := c.Compact(ctx, "soypetetech", "s1")
	if !errors.Is(err, ErrClearAfterCommit) {
		t.Fatalf("expected ErrClearAfterCommit, got %v", err)
	}
	var cae *ClearAfterCommitError
	if !errors.As(err, &cae) {
		t.Fatalf("expected *ClearAfterCommitError, got %T", err)
	}
	if len(cae.IDs) != 3 {
		t.Fatalf("expected 3 archived IDs, got %v", cae.IDs)
	}
	if len(archive.summaries) != 3 {
		t.Fatalf("expected 3 summaries committed, got %d", len(archive.summaries))
	}
	if got, _ := live.StreamMessages(ctx, "soypetetech", "s1"); len(got) != 3 {
		t.Fatalf("expected live messages intact after failed clear, got %d", len(got))
	}

	// Retry the clear with the archived IDs: only those are removed.
	if err := c.FinishClear(ctx, "soypetetech", "s1", cae.IDs); err != nil {
		t.Fatalf("FinishClear: %v", err)
	}
	if len(archive.summaries) != 3 {
		t.Errorf("expected archive unchanged after FinishClear, got %d summaries", len(archive.summaries))
	}
	if got, _ := live.StreamMessages(ctx, "soypetetech", "s1"); len(got) != 0 {
		t.Errorf("expected live cleared after FinishClear, got %d", len(got))
	}
}

// TestCompactor_RetryAfterClearAfterCommit proves that re-running Compact after
// a ClearAfterCommitError is the wrong retry: the archive is already compacted,
// so WriteSession returns ErrAlreadyCompacted and Compact must not clear the
// live data. FinishClear is the only correct retry.
func TestCompactor_RetryAfterClearAfterCommit(t *testing.T) {
	base := newFakeLive()
	live := &flakyLive{fakeLive: base, failFirst: true}
	archive := &compactedArchive{}
	sum := &fakeSummarizer{text: "a summary"}
	emb := &fakeEmbedder{vec: []float32{1, 0, 0}}
	c := NewCompactor(live, archive, sum, emb)
	ctx := context.Background()

	for _, m := range sampleMessages() {
		_ = live.Add(ctx, m)
	}

	// First run: archive commits, live clear fails.
	err := c.Compact(ctx, "soypetetech", "s1")
	var cae *ClearAfterCommitError
	if !errors.As(err, &cae) {
		t.Fatalf("expected *ClearAfterCommitError, got %v", err)
	}
	if !archive.compacted {
		t.Fatalf("expected the archive to be compacted")
	}

	// Re-running Compact is the wrong retry: the archive is already compacted,
	// so WriteSession returns ErrAlreadyCompacted and Compact must not clear the
	// live data.
	err = c.Compact(ctx, "soypetetech", "s1")
	if !errors.Is(err, ErrAlreadyCompacted) {
		t.Fatalf("expected ErrAlreadyCompacted when re-running Compact, got %v", err)
	}
	if got, _ := live.StreamMessages(ctx, "soypetetech", "s1"); len(got) != 3 {
		t.Fatalf("re-running Compact must not clear live data, got %d", len(got))
	}

	// FinishClear is the correct retry: it clears exactly the archived IDs.
	if err := c.FinishClear(ctx, "soypetetech", "s1", cae.IDs); err != nil {
		t.Fatalf("FinishClear: %v", err)
	}
	if got, _ := live.StreamMessages(ctx, "soypetetech", "s1"); len(got) != 0 {
		t.Errorf("expected live cleared after FinishClear, got %d", len(got))
	}
}

// TestCompactor_RerunDoesNotClearLateMessages is the regression test for the
// round-2 data-loss bug: a re-run on an already-compacted stream must not
// delete live messages it never archived.
func TestCompactor_RerunDoesNotClearLateMessages(t *testing.T) {
	live := newFakeLive()
	archive := &compactedArchive{}
	sum := &fakeSummarizer{text: "a summary"}
	emb := &fakeEmbedder{vec: []float32{1, 0, 0}}
	c := NewCompactor(live, archive, sum, emb)
	ctx := context.Background()

	// First compaction: one message, compacted and cleared.
	_ = live.Add(ctx, Message{ID: "1", Channel: "soypetetech", StreamID: "s1", User: "alice", Text: "go", Concepts: []ConceptID{"sw:Go"}, Time: time.Now()})
	if err := c.Compact(ctx, "soypetetech", "s1"); err != nil {
		t.Fatalf("first Compact: %v", err)
	}
	if got, _ := live.StreamMessages(ctx, "soypetetech", "s1"); len(got) != 0 {
		t.Fatalf("expected live cleared after first compact, got %d", len(got))
	}

	// A late message arrives after compaction.
	_ = live.Add(ctx, Message{ID: "late", Channel: "soypetetech", StreamID: "s1", User: "dave", Text: "late", Concepts: []ConceptID{"sw:Go"}, Time: time.Now()})

	// Re-running Compact must NOT clear the late message: the archive returns
	// ErrAlreadyCompacted, which Compact surfaces (not nil) and which leaves
	// live data untouched.
	err := c.Compact(ctx, "soypetetech", "s1")
	if !errors.Is(err, ErrAlreadyCompacted) {
		t.Fatalf("expected ErrAlreadyCompacted on re-run, got %v", err)
	}
	got, _ := live.StreamMessages(ctx, "soypetetech", "s1")
	if len(got) != 1 || got[0].ID != "late" {
		t.Errorf("expected the late message to survive the re-run, got %+v", got)
	}
	if len(archive.summaries) != 1 {
		t.Errorf("expected archive unchanged, got %d summaries", len(archive.summaries))
	}
}

func TestCompactor_DoubleRun(t *testing.T) {
	live := newFakeLive()
	archive := &compactedArchive{}
	sum := &fakeSummarizer{text: "a summary"}
	emb := &fakeEmbedder{vec: []float32{1, 0, 0}}
	c := NewCompactor(live, archive, sum, emb)
	ctx := context.Background()
	for _, m := range sampleMessages() {
		_ = live.Add(ctx, m)
	}

	if err := c.Compact(ctx, "soypetetech", "s1"); err != nil {
		t.Fatalf("first Compact: %v", err)
	}
	first := len(archive.summaries)

	// A re-run on the already-compacted stream, with live messages present: the
	// archive write returns ErrAlreadyCompacted, which Compact surfaces (not nil)
	// and which must not write again or clear the live data.
	for _, m := range sampleMessages() {
		_ = live.Add(ctx, m)
	}
	err := c.Compact(ctx, "soypetetech", "s1")
	if !errors.Is(err, ErrAlreadyCompacted) {
		t.Fatalf("expected ErrAlreadyCompacted on second run, got %v", err)
	}
	if len(archive.summaries) != first {
		t.Errorf("second run should not write again: got %d summaries, want %d", len(archive.summaries), first)
	}
	if got, _ := live.StreamMessages(ctx, "soypetetech", "s1"); len(got) != 3 {
		t.Errorf("second run must not clear live data, got %d messages", len(got))
	}
}

func TestCompactor_EmptyStream(t *testing.T) {
	live, archive, _, _, c := compactFixture()
	ctx := context.Background()

	if err := c.Compact(ctx, "soypetetech", "s-empty"); err != nil {
		t.Fatalf("Compact empty: %v", err)
	}
	if len(archive.written) != 0 {
		t.Errorf("expected no summaries for empty stream, got %d", len(archive.written))
	}
	if live.removeCalls != 0 {
		t.Errorf("expected no remove call for empty stream, got %d", live.removeCalls)
	}
}

func TestGroupByConcept(t *testing.T) {
	msgs := []Message{
		{User: "a", Concepts: []ConceptID{"sw:Go", "sw:Rust"}},
		{User: "b", Concepts: []ConceptID{"sw:Go"}},
		{User: "c", Concepts: nil},
	}
	groups := groupByConcept(msgs)
	if len(groups) != 3 {
		t.Fatalf("expected 3 groups, got %d", len(groups))
	}
	if len(groups["sw:Go"]) != 2 {
		t.Errorf("Go group: expected 2, got %d", len(groups["sw:Go"]))
	}
	if len(groups["sw:Rust"]) != 1 {
		t.Errorf("Rust group: expected 1, got %d", len(groups["sw:Rust"]))
	}
	if len(groups[Uncategorized]) != 1 {
		t.Errorf("Uncategorized group: expected 1, got %d", len(groups[Uncategorized]))
	}
}

func TestDistinctUsers(t *testing.T) {
	msgs := []Message{{User: "bob"}, {User: "alice"}, {User: "bob"}}
	got := distinctUsers(msgs)
	if len(got) != 2 || got[0] != "alice" || got[1] != "bob" {
		t.Errorf("distinctUsers = %v, want [alice bob]", got)
	}
}

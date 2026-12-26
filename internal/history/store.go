package history

import (
	"context"
	"errors"
	"fmt"
)

// ErrClearAfterCommit indicates that the archive commit succeeded but the
// subsequent live clear failed. The archive is durable and complete; the
// caller should retry the clear with Compactor.FinishClear, passing the IDs
// carried by the returned *ClearAfterCommitError.
var ErrClearAfterCommit = errors.New("archive committed but live clear failed")

// ErrAlreadyCompacted is returned by WriteSession when the stream has already
// been compacted. The archive is left untouched; the caller must not clear any
// live messages, because the messages it just re-read were not archived by this
// call (they are late messages left for an explicit recompaction).
var ErrAlreadyCompacted = errors.New("stream already compacted")

// ClearAfterCommitError is returned when the archive commit succeeded but the
// live clear failed. It carries the archived message IDs so a retry can clear
// exactly those (and only those) via Compactor.FinishClear, never touching a
// late message that was never archived. It matches ErrClearAfterCommit via
// errors.Is.
type ClearAfterCommitError struct {
	// IDs are the live message IDs that were archived and must be cleared.
	IDs []string
	// Err is the underlying clear failure.
	Err error
}

func (e *ClearAfterCommitError) Error() string {
	return fmt.Sprintf("%s: %v", ErrClearAfterCommit, e.Err)
}

func (e *ClearAfterCommitError) Unwrap() error { return e.Err }

func (e *ClearAfterCommitError) Is(target error) bool {
	return target == ErrClearAfterCommit
}

// LiveStore holds live (not yet compacted) chat messages for the current
// window. Implementations must tag every stored key with a TTL so live data
// cannot pile up.
type LiveStore interface {
	// Add stores a message with its embedding and concept IDs.
	Add(ctx context.Context, msg Message) error
	// Search returns the most similar live messages in this channel to the
	// query embedding, up to limit. Only this channel's messages are searched.
	Search(ctx context.Context, channel string, embedding []float32, limit int) ([]Message, error)
	// StreamMessages returns all live messages for a stream, oldest first.
	StreamMessages(ctx context.Context, channel, streamID string) ([]Message, error)
	// RemoveMessages removes exactly the live messages with the given IDs from
	// this stream. It never removes a message that was not in the snapshot the
	// caller passed, so a message added after the snapshot is read survives.
	RemoveMessages(ctx context.Context, channel, streamID string, ids []string) error
	// DeleteUser removes all live messages authored by user in this channel,
	// matching the username case-insensitively (via NormalizeUser). It returns
	// the number of messages removed.
	DeleteUser(ctx context.Context, channel, user string) (int, error)
}

// LiveSource is the read/clear subset of LiveStore that the Compactor uses.
// Depending on this small interface keeps the Compactor decoupled from the
// write-side (Add) and search-side (Search) of the live store.
type LiveSource interface {
	StreamMessages(ctx context.Context, channel, streamID string) ([]Message, error)
	RemoveMessages(ctx context.Context, channel, streamID string, ids []string) error
}

// LiveSearcher is the read-only search a history.search tool needs from the
// live store, kept separate from the write-side interfaces.
type LiveSearcher interface {
	Search(ctx context.Context, channel string, embedding []float32, limit int) ([]Message, error)
}

// ArchiveStore holds compacted, durable per-concept summaries. It stores
// summaries, never raw chat.
type ArchiveStore interface {
	// WriteSession persists a stream's summaries atomically in one
	// transaction. A stream is compacted at most once: the first successful
	// write marks the session compacted, and any later WriteSession for the
	// same stream is a no-op. This guarantees a re-run (late messages, TTL
	// expiry, or a retry after a failed live clear) can never replace or
	// shrink the archive. Messages that arrive after the first compaction are
	// left for an explicit recompaction.
	WriteSession(ctx context.Context, session StreamSession, summaries []Summary) error
	// Search returns the most similar archived summaries in this channel to
	// the query embedding, up to limit.
	Search(ctx context.Context, channel string, embedding []float32, limit int) ([]Summary, error)
	// DeleteUser removes every archived summary in this channel that names
	// user, matching the username case-insensitively. A summary is deleted
	// whole (not a user-scoped copy), so other users in that summary lose it
	// too; streams left with no summaries are pruned, scoped to this channel.
	// It returns the number of summary rows removed.
	DeleteUser(ctx context.Context, channel, user string) (int, error)
}

// ArchiveSink is the write subset of ArchiveStore that the Compactor uses.
// Depending on this small interface keeps the Compactor decoupled from the
// search-side (Search) and deletion-side (DeleteUser) of the archive.
type ArchiveSink interface {
	WriteSession(ctx context.Context, session StreamSession, summaries []Summary) error
}

// ArchiveSearcher is the read-only search a history.search tool needs from the
// archive, kept separate from the write-side interfaces.
type ArchiveSearcher interface {
	Search(ctx context.Context, channel string, embedding []float32, limit int) ([]Summary, error)
}

// Embedder generates a vector for a single piece of text.
type Embedder interface {
	Embed(ctx context.Context, text string) ([]float32, error)
}

// Summarizer compacts a group of messages about one concept into a single
// summary string.
type Summarizer interface {
	Summarize(ctx context.Context, conceptID ConceptID, messages []Message) (string, error)
}

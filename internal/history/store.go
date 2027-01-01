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
// call (they are late messages that expire with the live TTL). Compact wraps and
// returns it so a re-run is visible, not silently nil.
var ErrAlreadyCompacted = errors.New("stream already compacted")

// ErrSessionKeyMismatch is returned by WriteSession when a summary's Channel or
// StreamID does not match the session's. A summary must belong to the session it
// is written under; a mismatch would file it under the wrong stream.
var ErrSessionKeyMismatch = errors.New("summary does not match the session key")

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
// cannot pile up. It is composed of the narrow read (LiveSource), search
// (LiveSearcher), write (Add), and delete (DeleteUser) capabilities.
type LiveStore interface {
	LiveSource
	LiveSearcher
	// Add stores a message with its embedding and concept IDs.
	Add(ctx context.Context, msg Message) error
	// DeleteUser removes all live messages authored by user in this channel,
	// matching the username case-insensitively (via NormalizeUser). It returns
	// the number of messages removed.
	//
	// It is for rare moderation use, not a hot path: the Redis implementation
	// scans every key in the database (see RedisLiveStore.DeleteUser for its
	// cost and limits, such as vectors whose message hash was evicted first).
	//
	// On error it returns 0, but the work may be partly done: some of the
	// user's messages may already be removed from the indexes while their
	// hashes remain. Retrying DeleteUser completes it, because it finds the
	// messages by their hashes, not by the indexes.
	DeleteUser(ctx context.Context, channel, user string) (int, error)
}

// LiveSource is the read/clear subset of LiveStore that the Compactor uses.
// Depending on this small interface keeps the Compactor decoupled from the
// write-side (Add) and search-side (Search) of the live store.
//
// StreamMessages skips messages that have expired and prunes their stale index
// entries as it reads. Pruning is best effort: a failed prune is logged, not
// returned, so it never fails a read or a compaction.
type LiveSource interface {
	StreamMessages(ctx context.Context, channel, streamID string) ([]Message, error)
	RemoveMessages(ctx context.Context, channel, streamID string, ids []string) error
}

// LiveSearcher is the search a history.search tool needs from the live store,
// kept separate from the write-side interfaces. Search skips messages that have
// expired and prunes their stale index entries as it reads (best effort: a
// failed prune is logged, not returned). It adds and changes no messages.
type LiveSearcher interface {
	Search(ctx context.Context, channel string, embedding []float32, limit int) ([]Message, error)
}

// ArchiveStore holds compacted, durable per-concept summaries. It stores
// summaries, never raw chat. It is composed of the narrow write (ArchiveSink),
// search (ArchiveSearcher), and delete (DeleteUser) capabilities.
type ArchiveStore interface {
	ArchiveSink
	ArchiveSearcher
	// DeleteUser removes every archived summary in this channel that names
	// user, matching the username case-insensitively. A summary is deleted
	// whole (not a user-scoped copy). It does not prune stream_sessions rows:
	// those are the compacted_at tombstones, and removing one would let the
	// stream be compacted again and bring the deleted content back. It returns
	// the number of summary rows removed.
	DeleteUser(ctx context.Context, channel, user string) (int, error)
}

// ArchiveSink is the write subset of ArchiveStore that the Compactor uses.
// Depending on this small interface keeps the Compactor decoupled from the
// search-side (Search) and deletion-side (DeleteUser) of the archive.
type ArchiveSink interface {
	// WriteSession persists a stream's summaries atomically in one
	// transaction. A stream is compacted at most once: the first successful
	// write marks the session compacted, and any later WriteSession for the
	// same stream returns ErrAlreadyCompacted (matchable with errors.Is) and
	// leaves the archive unchanged. This guarantees a re-run (late messages,
	// TTL expiry, or a retry after a failed live clear) can never replace or
	// shrink the archive. The Compactor relies on ErrAlreadyCompacted to know
	// it must not clear any live messages.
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

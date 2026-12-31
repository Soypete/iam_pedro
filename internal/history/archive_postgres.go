package history

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/lib/pq"

	"github.com/Soypete/twitch-llm-bot/internal/ontology"
)

// PostgresArchiveStore implements ArchiveStore on Postgres (pgvector). It
// stores compacted per-concept summaries, never raw chat.
type PostgresArchiveStore struct {
	db *sqlx.DB
}

// NewPostgresArchiveStore returns an ArchiveStore backed by db.
func NewPostgresArchiveStore(db *sqlx.DB) *PostgresArchiveStore {
	return &PostgresArchiveStore{db: db}
}

var _ ArchiveStore = (*PostgresArchiveStore)(nil)

// WriteSession persists a stream's summaries atomically in one transaction.
// A stream is compacted at most once: the first successful write marks the
// session compacted, and any later WriteSession for the same stream returns
// ErrAlreadyCompacted (matchable with errors.Is) and leaves the archive
// unchanged, so a re-run can never replace or shrink the archive.
func (s *PostgresArchiveStore) WriteSession(ctx context.Context, session StreamSession, summaries []Summary) error {
	// Validate the session key and the summaries before opening a transaction
	// so a bad batch fails fast without touching the database.
	if session.Channel == "" || session.StreamID == "" {
		return fmt.Errorf("session requires a non-empty channel and stream ID")
	}
	// Normalize on a clone so the caller's summaries slice is left untouched.
	summaries = slices.Clone(summaries)
	for i, sum := range summaries {
		if sum.Channel != session.Channel || sum.StreamID != session.StreamID {
			return fmt.Errorf("summary %d key (%s/%s) does not match session (%s/%s): %w",
				i, sum.Channel, sum.StreamID, session.Channel, session.StreamID, ErrSessionKeyMismatch)
		}
		parsed, err := ontology.ParseConceptID(string(sum.ConceptID))
		if err != nil {
			return fmt.Errorf("summary %d has an invalid concept ID %q: %w", i, sum.ConceptID, err)
		}
		// Store the canonical form so "<sw:Go>" is filed as sw:Go.
		summaries[i].ConceptID = parsed
		if len(sum.Embedding) > 0 && len(sum.Embedding) != EmbeddingDim {
			return fmt.Errorf("summary %d (%s) has a %d-dim embedding, want %d", i, parsed, len(sum.Embedding), EmbeddingDim)
		}
	}

	tx, err := s.db.BeginTxx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	// Insert the session row. ON CONFLICT DO NOTHING makes the first writer
	// win: if the row already exists the stream is already compacted, and we
	// must not replace or shrink the archive. RowsAffected()==0 signals that
	// case (it also avoids a PK error on a concurrent first write).
	res, err := tx.ExecContext(ctx, `
		INSERT INTO stream_sessions (channel, stream_id, started_at, ended_at, message_count, compacted_at)
		VALUES ($1, $2, $3, $4, $5, NOW())
		ON CONFLICT (channel, stream_id) DO NOTHING`,
		session.Channel, session.StreamID, session.StartedAt, session.EndedAt, session.MessageCount)
	if err != nil {
		return fmt.Errorf("insert session: %w", err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("rows affected: %w", err)
	}
	if affected == 0 {
		// Already compacted: leave the existing archive untouched and tell the
		// caller so it does not clear live messages it never archived.
		return ErrAlreadyCompacted
	}

	for _, sum := range summaries {
		// An empty embedding is stored as NULL (not vector-searchable); a
		// non-empty one is validated to EmbeddingDim above. Users are stored
		// normalized so DeleteUser can match them exactly.
		var embedding any
		if len(sum.Embedding) > 0 {
			embedding = vectorLiteral(sum.Embedding)
		}
		users := make([]string, len(sum.Users))
		for i, u := range sum.Users {
			users[i] = NormalizeUser(u)
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO session_summaries (channel, stream_id, concept_id, summary, embedding, message_count, users)
			VALUES ($1, $2, $3, $4, $5, $6, $7)`,
			session.Channel, session.StreamID, string(sum.ConceptID), sum.Text, embedding, sum.MessageCount, pq.Array(users)); err != nil {
			return fmt.Errorf("insert summary %s: %w", sum.ConceptID, err)
		}
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit: %w", err)
	}
	return nil
}

// Search returns the most similar archived summaries in this channel to the
// query embedding, up to limit.
func (s *PostgresArchiveStore) Search(ctx context.Context, channel string, embedding []float32, limit int) ([]Summary, error) {
	if len(embedding) == 0 {
		return nil, nil
	}
	if limit <= 0 {
		limit = 10
	}
	vec := vectorLiteral(embedding)
	query := `
		SELECT stream_id, concept_id, summary, message_count, users, created_at, channel
		FROM session_summaries
		WHERE channel = $1 AND embedding IS NOT NULL
		ORDER BY embedding <=> $2
		LIMIT $3`
	var rows []summaryRow
	if err := s.db.SelectContext(ctx, &rows, query, channel, vec, limit); err != nil {
		return nil, fmt.Errorf("search summaries: %w", err)
	}
	results := make([]Summary, len(rows))
	for i, r := range rows {
		results[i] = Summary{
			StreamID:     r.StreamID,
			Channel:      r.Channel,
			ConceptID:    ConceptID(r.ConceptID),
			Text:         r.Text,
			MessageCount: r.MessageCount,
			Users:        []string(r.Users),
			CreatedAt:    r.CreatedAt,
		}
	}
	return results, nil
}

// summaryRow mirrors a session_summaries row for scanning. Users uses
// pq.StringArray because lib/pq returns array columns as raw bytes that the
// default scanner will not coerce into []string.
type summaryRow struct {
	StreamID     string         `db:"stream_id"`
	Channel      string         `db:"channel"`
	ConceptID    string         `db:"concept_id"`
	Text         string         `db:"summary"`
	MessageCount int            `db:"message_count"`
	Users        pq.StringArray `db:"users"`
	CreatedAt    time.Time      `db:"created_at"`
}

// DeleteUser removes every archived summary in this channel that names user,
// matching the username case-insensitively. A summary is deleted whole (not a
// user-scoped copy). It does not prune stream_sessions rows: those are the
// compacted_at tombstones, and removing one would let the stream be compacted
// again and bring the deleted content back. It returns the number of summary
// rows removed.
func (s *PostgresArchiveStore) DeleteUser(ctx context.Context, channel, user string) (int, error) {
	// Users are stored normalized (see WriteSession), so normalize the input
	// and match exactly.
	res, err := s.db.ExecContext(ctx, `
		DELETE FROM session_summaries
		WHERE channel = $1 AND EXISTS (
			SELECT 1 FROM unnest(users) AS u WHERE u = $2)`, channel, NormalizeUser(user))
	if err != nil {
		return 0, fmt.Errorf("delete user summaries: %w", err)
	}
	removed, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("rows affected: %w", err)
	}
	return int(removed), nil
}

// vectorLiteral converts a non-empty float32 slice to the pgvector text form
// ("[0.1,0.2,...]") using shortest round-trip 'g' formatting so no precision
// is lost. Callers must pass nil for an empty embedding (stored as NULL); this
// returns "" for an empty slice and must not be used in that case.
func vectorLiteral(arr []float32) string {
	if len(arr) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteByte('[')
	buf := make([]byte, 0, 24)
	for i, v := range arr {
		if i > 0 {
			b.WriteByte(',')
		}
		buf = buf[:0]
		buf = strconv.AppendFloat(buf, float64(v), 'g', -1, 32)
		b.Write(buf)
	}
	b.WriteByte(']')
	return b.String()
}

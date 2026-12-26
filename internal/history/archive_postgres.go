package history

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/lib/pq"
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
// session compacted, and any later WriteSession for the same stream is a
// no-op, so a re-run can never replace or shrink the archive.
func (s *PostgresArchiveStore) WriteSession(ctx context.Context, session StreamSession, summaries []Summary) error {
	tx, err := s.db.BeginTxx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	// Lock the session row (if any) and check whether it is already compacted.
	var compactedAt sql.NullTime
	err = tx.QueryRowxContext(ctx,
		`SELECT compacted_at FROM stream_sessions WHERE stream_id = $1 FOR UPDATE`,
		session.StreamID).Scan(&compactedAt)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("check compacted: %w", err)
	}
	if compactedAt.Valid {
		// Already compacted: leave the existing archive untouched.
		return nil
	}

	if _, err := tx.ExecContext(ctx, `
		INSERT INTO stream_sessions (stream_id, channel, started_at, ended_at, message_count, compacted_at)
		VALUES ($1, $2, $3, $4, $5, NOW())`,
		session.StreamID, session.Channel, session.StartedAt, session.EndedAt, session.MessageCount); err != nil {
		return fmt.Errorf("insert session: %w", err)
	}

	for _, sum := range summaries {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO session_summaries (stream_id, concept_id, summary, embedding, message_count, users)
			VALUES ($1, $2, $3, $4, $5, $6)`,
			sum.StreamID, sum.ConceptID, sum.Text, vectorLiteral(sum.Embedding), sum.MessageCount, pq.Array(sum.Users)); err != nil {
			return fmt.Errorf("insert summary %s: %w", sum.ConceptID, err)
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO session_concepts (stream_id, concept_id, message_count)
			VALUES ($1, $2, $3)`,
			sum.StreamID, sum.ConceptID, sum.MessageCount); err != nil {
			return fmt.Errorf("insert concept %s: %w", sum.ConceptID, err)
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
	if limit <= 0 {
		limit = 10
	}
	vec := vectorLiteral(embedding)
	query := `
		SELECT s.stream_id, s.concept_id, s.summary, s.message_count, s.users, s.created_at, ss.channel
		FROM session_summaries s
		JOIN stream_sessions ss ON ss.stream_id = s.stream_id
		WHERE ss.channel = $1 AND s.embedding IS NOT NULL
		ORDER BY s.embedding <=> $2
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
			ConceptID:    r.ConceptID,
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

// DeleteUser removes archived summaries that name user in this channel, then
// cleans up concepts and sessions that no longer reference any summary.
func (s *PostgresArchiveStore) DeleteUser(ctx context.Context, channel, user string) error {
	tx, err := s.db.BeginTxx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(ctx, `
		DELETE FROM session_summaries s
		WHERE s.stream_id IN (SELECT stream_id FROM stream_sessions WHERE channel = $1)
		  AND $2 = ANY(s.users)`, channel, user); err != nil {
		return fmt.Errorf("delete user summaries: %w", err)
	}

	if _, err := tx.ExecContext(ctx, `
		DELETE FROM session_concepts sc
		WHERE NOT EXISTS (
			SELECT 1 FROM session_summaries s
			WHERE s.stream_id = sc.stream_id AND s.concept_id = sc.concept_id)`); err != nil {
		return fmt.Errorf("prune concepts: %w", err)
	}

	if _, err := tx.ExecContext(ctx, `
		DELETE FROM stream_sessions ss
		WHERE NOT EXISTS (
			SELECT 1 FROM session_summaries s WHERE s.stream_id = ss.stream_id)`); err != nil {
		return fmt.Errorf("prune sessions: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit: %w", err)
	}
	return nil
}

// vectorLiteral converts a float32 slice to the pgvector text form
// ("[0.1,0.2,...]"). An empty slice yields "[]" so the column stays NULL-free
// only when a real embedding is present.
func vectorLiteral(arr []float32) string {
	if len(arr) == 0 {
		return "[]"
	}
	var b strings.Builder
	b.WriteByte('[')
	for i, v := range arr {
		if i > 0 {
			b.WriteByte(',')
		}
		fmt.Fprintf(&b, "%f", v)
	}
	b.WriteByte(']')
	return b.String()
}

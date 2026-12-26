package history

import (
	"context"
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
// It is idempotent: the stream's previous summaries and concepts are replaced
// by the new set, so running it twice for the same stream is safe.
func (s *PostgresArchiveStore) WriteSession(ctx context.Context, session StreamSession, summaries []Summary) error {
	tx, err := s.db.BeginTxx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(ctx, `
		INSERT INTO stream_sessions (stream_id, channel, started_at, ended_at, message_count)
		VALUES ($1, $2, $3, $4, $5)
		ON CONFLICT (stream_id) DO UPDATE SET
			channel = EXCLUDED.channel,
			started_at = EXCLUDED.started_at,
			ended_at = EXCLUDED.ended_at,
			message_count = EXCLUDED.message_count`,
		session.StreamID, session.Channel, session.StartedAt, session.EndedAt, session.MessageCount); err != nil {
		return fmt.Errorf("upsert session: %w", err)
	}

	if _, err := tx.ExecContext(ctx, `DELETE FROM session_summaries WHERE stream_id = $1`, session.StreamID); err != nil {
		return fmt.Errorf("clear summaries: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM session_concepts WHERE stream_id = $1`, session.StreamID); err != nil {
		return fmt.Errorf("clear concepts: %w", err)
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

-- +goose Up
-- session_concepts: a lightweight per-stream index of the concepts that
-- appeared and how often, without loading the summaries.
CREATE TABLE IF NOT EXISTS session_concepts (
    channel       TEXT NOT NULL,
    stream_id     TEXT NOT NULL,
    concept_id    TEXT NOT NULL,
    message_count INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY (channel, stream_id, concept_id),
    FOREIGN KEY (channel, stream_id) REFERENCES stream_sessions (channel, stream_id) ON DELETE CASCADE
);

CREATE INDEX IF NOT EXISTS idx_session_concepts_concept ON session_concepts (concept_id);

-- +goose Down
DROP INDEX IF EXISTS idx_session_concepts_concept;
DROP TABLE IF EXISTS session_concepts;

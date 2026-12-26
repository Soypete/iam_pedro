-- +goose Up
-- session_summaries: one compacted summary per (stream, concept). Stores the
-- summary text and its 768-dim embedding plus the distinct users who
-- contributed to the group. It never stores raw chat.
CREATE TABLE IF NOT EXISTS session_summaries (
    channel       TEXT NOT NULL,
    stream_id     TEXT NOT NULL,
    concept_id    TEXT NOT NULL,
    summary       TEXT NOT NULL,
    embedding     vector(768),
    message_count INTEGER NOT NULL DEFAULT 0,
    users         TEXT[] NOT NULL DEFAULT '{}',
    created_at    TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (channel, stream_id, concept_id),
    FOREIGN KEY (channel, stream_id) REFERENCES stream_sessions (channel, stream_id) ON DELETE CASCADE
);

CREATE INDEX IF NOT EXISTS idx_session_summaries_stream ON session_summaries (channel, stream_id);
CREATE INDEX IF NOT EXISTS idx_session_summaries_embedding
    ON session_summaries USING ivfflat (embedding vector_cosine_ops) WITH (lists = 100);

-- +goose Down
DROP INDEX IF EXISTS idx_session_summaries_embedding;
DROP INDEX IF EXISTS idx_session_summaries_stream;
DROP TABLE IF EXISTS session_summaries;

-- +goose Up
-- stream_sessions: one row per compacted stream. The Compactor writes a
-- stream's summaries here in a single transaction at stream end.
CREATE TABLE IF NOT EXISTS stream_sessions (
    channel       TEXT NOT NULL,
    stream_id     TEXT NOT NULL,
    started_at    TIMESTAMPTZ NOT NULL,
    ended_at      TIMESTAMPTZ NOT NULL,
    message_count INTEGER NOT NULL DEFAULT 0,
    compacted_at  TIMESTAMPTZ,
    created_at    TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (channel, stream_id)
);

CREATE INDEX IF NOT EXISTS idx_stream_sessions_channel ON stream_sessions (channel);

-- +goose Down
DROP INDEX IF EXISTS idx_stream_sessions_channel;
DROP TABLE IF EXISTS stream_sessions;

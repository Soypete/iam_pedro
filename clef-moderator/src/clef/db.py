"""The one SQLite file: schema steps and how to open it.

The schema is versioned with ``PRAGMA user_version``: each entry in
``MIGRATIONS`` runs once, in order. Add new steps at the end; never edit old ones.
"""

from __future__ import annotations

import sqlite3
from datetime import UTC, datetime
from pathlib import Path

MIGRATIONS: tuple[str, ...] = (
    """
    CREATE TABLE flags (
        flag_id          INTEGER PRIMARY KEY AUTOINCREMENT,
        dedupe_key       TEXT    NOT NULL UNIQUE,
        message_id       INTEGER NOT NULL,
        guild_id         INTEGER NOT NULL,
        channel_id       INTEGER NOT NULL,
        author_id        INTEGER NOT NULL,
        jump_url         TEXT    NOT NULL,
        text             TEXT,
        posted_at        TEXT    NOT NULL,
        scored_at        TEXT    NOT NULL,
        route            TEXT    NOT NULL CHECK (route IN ('review', 'owner_ping')),
        flags_json       TEXT    NOT NULL,
        source           TEXT    NOT NULL,
        card_message_id  INTEGER,
        decision         TEXT,
        decided_by       INTEGER,
        decided_at       TEXT
    );
    CREATE TABLE decision_attempts (
        id        INTEGER PRIMARY KEY AUTOINCREMENT,
        flag_id   INTEGER NOT NULL,
        actor_id  INTEGER NOT NULL,
        action    TEXT    NOT NULL,
        outcome   TEXT    NOT NULL,
        at        TEXT    NOT NULL
    );
    """,
    # 2 (chapter 5): the queue, the score log, and when a flag's text was deleted.
    """
    CREATE TABLE jobs (
        seq            INTEGER PRIMARY KEY AUTOINCREMENT,  -- arrival order
        message_id     INTEGER NOT NULL UNIQUE,
        guild_id       INTEGER NOT NULL,
        channel_id     INTEGER NOT NULL,
        author_id      INTEGER NOT NULL,
        jump_url       TEXT    NOT NULL,
        text           TEXT    NOT NULL,
        channel_topic  TEXT    NOT NULL,
        posted_at      TEXT    NOT NULL,
        enqueued_at    TEXT    NOT NULL,
        attempts       INTEGER NOT NULL DEFAULT 0
    );
    CREATE TABLE scored (
        message_id   INTEGER PRIMARY KEY,
        channel_id   INTEGER NOT NULL,
        posted_at    TEXT    NOT NULL,
        scored_at    TEXT    NOT NULL,
        route        TEXT    NOT NULL,
        scores_json  TEXT    NOT NULL
    );
    ALTER TABLE flags ADD COLUMN text_deleted_at TEXT;
    """,
    # 3 (chapter 7): self-harm never waits. Jobs get a priority (0 is scored first);
    # flags remember when their card was posted and how often the owner was reminded.
    """
    ALTER TABLE jobs ADD COLUMN priority INTEGER NOT NULL DEFAULT 1;
    ALTER TABLE flags ADD COLUMN card_posted_at TEXT;
    ALTER TABLE flags ADD COLUMN reminders_sent INTEGER NOT NULL DEFAULT 0;
    ALTER TABLE flags ADD COLUMN last_reminded_at TEXT;
    """,
    # 4 (chapter 8): a record of every retention purge.
    """
    CREATE TABLE purge_runs (
        id                  INTEGER PRIMARY KEY AUTOINCREMENT,
        at                  TEXT    NOT NULL,
        flag_texts_deleted  INTEGER NOT NULL,
        jobs_expired        INTEGER NOT NULL
    );
    """,
    # 5 (deployment): every action the bot tried, Kei's answer, and its undo. Ids only.
    """
    CREATE TABLE actions (
        action_id      INTEGER PRIMARY KEY AUTOINCREMENT,
        flag_id        INTEGER NOT NULL,
        kind           TEXT    NOT NULL CHECK (kind IN
                           ('warn', 'timeout', 'clear_timeout', 'retract_warning')),
        category       TEXT    NOT NULL,
        guild_id       INTEGER NOT NULL,
        channel_id     INTEGER NOT NULL,
        message_id     INTEGER NOT NULL,
        user_id        INTEGER NOT NULL,
        duration_s     INTEGER NOT NULL CHECK (duration_s BETWEEN 0 AND 86400),
        reason         TEXT    NOT NULL,
        outcome        TEXT    NOT NULL CHECK (outcome IN ('done', 'denied', 'refused', 'failed')),
        kei_span_id    TEXT,
        kei_session_id TEXT,
        kei_reason     TEXT,
        kei_policy_id  TEXT,
        reply_id       INTEGER,
        undo_of        INTEGER REFERENCES actions(action_id),
        undone_by      INTEGER REFERENCES actions(action_id),
        actor_id       INTEGER,
        at             TEXT    NOT NULL
    );
    CREATE UNIQUE INDEX actions_one_auto_per_flag ON actions(flag_id) WHERE undo_of IS NULL;
    CREATE INDEX actions_by_user ON actions(user_id, kind, at);
    """,
    # 6 (bug fix): a "started" row is written before the Discord call, so a crash
    # between acting and logging can no longer look like "never tried". SQLite
    # cannot change a CHECK in place, so the table is rebuilt; rows and ids kept.
    """
    CREATE TABLE actions_new (
        action_id      INTEGER PRIMARY KEY AUTOINCREMENT,
        flag_id        INTEGER NOT NULL,
        kind           TEXT    NOT NULL CHECK (kind IN
                           ('warn', 'timeout', 'clear_timeout', 'retract_warning')),
        category       TEXT    NOT NULL,
        guild_id       INTEGER NOT NULL,
        channel_id     INTEGER NOT NULL,
        message_id     INTEGER NOT NULL,
        user_id        INTEGER NOT NULL,
        duration_s     INTEGER NOT NULL CHECK (duration_s BETWEEN 0 AND 86400),
        reason         TEXT    NOT NULL,
        outcome        TEXT    NOT NULL CHECK (outcome IN
                           ('done', 'denied', 'refused', 'failed', 'started')),
        kei_span_id    TEXT,
        kei_session_id TEXT,
        kei_reason     TEXT,
        kei_policy_id  TEXT,
        reply_id       INTEGER,
        undo_of        INTEGER REFERENCES actions(action_id),
        undone_by      INTEGER REFERENCES actions(action_id),
        actor_id       INTEGER,
        at             TEXT    NOT NULL
    );
    INSERT INTO actions_new (
        action_id, flag_id, kind, category, guild_id, channel_id, message_id, user_id,
        duration_s, reason, outcome, kei_span_id, kei_session_id, kei_reason,
        kei_policy_id, reply_id, undo_of, undone_by, actor_id, at
    )
    SELECT action_id, flag_id, kind, category, guild_id, channel_id, message_id, user_id,
           duration_s, reason, outcome, kei_span_id, kei_session_id, kei_reason,
           kei_policy_id, reply_id, undo_of, undone_by, actor_id, at
    FROM actions;
    -- Keep the higher of the old counter and the copied ids: Undo buttons carry
    -- action ids, so an id whose row was deleted must never be reused.
    UPDATE sqlite_sequence SET seq =
        (SELECT max(seq) FROM sqlite_sequence WHERE name IN ('actions', 'actions_new'))
    WHERE name = 'actions_new';
    DROP TABLE actions;
    ALTER TABLE actions_new RENAME TO actions;
    CREATE UNIQUE INDEX actions_one_auto_per_flag ON actions(flag_id) WHERE undo_of IS NULL;
    CREATE INDEX actions_by_user ON actions(user_id, kind, at);
    """,
    # 7: historical purges also need their Discord card checked once.
    """
    ALTER TABLE flags ADD COLUMN card_text_cleared_at TEXT;
    ALTER TABLE purge_runs ADD COLUMN cards_pending INTEGER NOT NULL DEFAULT 0;
    """,
)


def migrate(conn: sqlite3.Connection, migrations: tuple[str, ...] = MIGRATIONS) -> None:
    current = int(conn.execute("PRAGMA user_version").fetchone()[0])
    if current > len(migrations):
        raise RuntimeError(f"database schema {current} is newer than this code ({len(migrations)})")
    for number, script in enumerate(migrations[current:], start=current + 1):
        conn.executescript(f"BEGIN;\n{script}\nPRAGMA user_version = {number};\nCOMMIT;")


def connect(path: Path) -> sqlite3.Connection:
    conn = sqlite3.connect(str(path))
    conn.row_factory = sqlite3.Row
    # Overwrite deleted rows with zeros, so purged text doesn't linger in free pages.
    conn.execute("PRAGMA secure_delete = ON")
    # The bot and clef-score-queue / clef-purge may share the file.
    conn.execute("PRAGMA busy_timeout = 5000")
    migrate(conn)
    return conn


def ts(value: datetime) -> str:
    if value.tzinfo is None:
        raise ValueError("times must be timezone-aware")
    # Always UTC, so stored times compare correctly as text.
    return value.astimezone(UTC).isoformat()


def dt(value: str | None) -> datetime | None:
    return datetime.fromisoformat(value) if value is not None else None

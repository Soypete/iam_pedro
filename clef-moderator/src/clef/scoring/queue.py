"""The SQLite queue of messages waiting for Clef, and the score log.

A job holds the message text only while it waits. Once scored, the job is
deleted: a flagged message's text moves into ``flags`` (kept until the decision
plus the retention period); an unflagged message leaves only ids and scores in
``scored``.
"""

from __future__ import annotations

import json
import sqlite3
from collections.abc import Callable
from dataclasses import dataclass
from datetime import UTC, datetime

from ..bot.intake import Enqueued, IncomingMessage
from ..client import ChoiceAnswer, ClefResponse, NoulAnswer, ScoreAnswer
from ..db import dt, ts


@dataclass(frozen=True)
class Job:
    message: IncomingMessage
    channel_topic: str
    enqueued_at: datetime
    attempts: int


class SqliteQueue:
    """Satisfies ``clef.bot.intake.MessageQueue``; survives restarts."""

    def __init__(
        self,
        conn: sqlite3.Connection,
        max_size: int,
        clock: Callable[[], datetime] = lambda: datetime.now(UTC),
    ) -> None:
        self.conn = conn
        self.max_size = max_size
        self._clock = clock

    def count(self) -> int:
        return int(self.conn.execute("SELECT COUNT(*) FROM jobs").fetchone()[0])

    def put(self, message: IncomingMessage, channel_topic: str) -> Enqueued:
        if message.guild_id is None:
            raise ValueError("only server messages are queued")
        exists = self.conn.execute(
            "SELECT 1 FROM jobs WHERE message_id = ?", (message.message_id,)
        ).fetchone()
        if exists:
            return Enqueued.DUPLICATE
        if self.count() >= self.max_size:
            return Enqueued.FULL
        with self.conn:
            self.conn.execute(
                """INSERT INTO jobs (message_id, guild_id, channel_id, author_id, jump_url, text,
                   channel_topic, posted_at, enqueued_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)""",
                (
                    message.message_id,
                    message.guild_id,
                    message.channel_id,
                    message.author_id,
                    message.jump_url,
                    message.text,
                    channel_topic,
                    ts(message.posted_at),
                    ts(self._clock()),
                ),
            )
        return Enqueued.NEW

    def pending(self, limit: int) -> list[Job]:
        """Urgent first (priority 0), then in the order they arrived."""
        rows = self.conn.execute(
            "SELECT * FROM jobs ORDER BY priority, seq LIMIT ?", (limit,)
        ).fetchall()
        return [self._job(r) for r in rows]

    @staticmethod
    def _job(row: sqlite3.Row) -> Job:
        posted, enqueued = dt(row["posted_at"]), dt(row["enqueued_at"])
        if posted is None or enqueued is None:
            raise ValueError(f"job {row['message_id']}: missing times")
        message = IncomingMessage(
            message_id=row["message_id"],
            guild_id=row["guild_id"],
            channel_id=row["channel_id"],
            author_id=row["author_id"],
            author_is_bot=False,
            is_webhook=False,
            text=row["text"],
            posted_at=posted,
            jump_url=row["jump_url"],
        )
        return Job(message, row["channel_topic"], enqueued, row["attempts"])

    def prioritize(self, message_id: int) -> None:
        """Score this message first in the next window (a self-harm phrase matched)."""
        with self.conn:
            self.conn.execute("UPDATE jobs SET priority = 0 WHERE message_id = ?", (message_id,))

    def mark_failed(self, message_id: int) -> int:
        with self.conn:
            self.conn.execute(
                "UPDATE jobs SET attempts = attempts + 1 WHERE message_id = ?", (message_id,)
            )
        row = self.conn.execute(
            "SELECT attempts FROM jobs WHERE message_id = ?", (message_id,)
        ).fetchone()
        return int(row["attempts"]) if row else 0

    def remove(self, message_id: int) -> None:
        with self.conn:
            self.conn.execute("DELETE FROM jobs WHERE message_id = ?", (message_id,))


def scores_of(response: ClefResponse) -> dict[str, float]:
    """Numbers only: p(yes) per noul question, each option's share, the expected level."""
    scores: dict[str, float] = {}
    for qid, answer in response.answers.items():
        if isinstance(answer, NoulAnswer):
            scores[qid] = answer.p_true
        elif isinstance(answer, ChoiceAnswer):
            scores.update({f"{qid}.{opt}": p for opt, p in answer.probabilities.items()})
        elif isinstance(answer, ScoreAnswer):
            scores[qid] = answer.score
    return scores


@dataclass(frozen=True)
class ScoredRow:
    message_id: int
    channel_id: int
    posted_at: datetime
    scored_at: datetime
    route: str
    """log_only, review, owner_ping, error (gave up) or expired (waited too long)."""
    scores: dict[str, float]


class ScoreLog:
    """Ids, times, route and scores for every message that left the queue. No text."""

    def __init__(self, conn: sqlite3.Connection) -> None:
        self.conn = conn

    def record(
        self,
        message_id: int,
        channel_id: int,
        posted_at: datetime,
        scored_at: datetime,
        route: str,
        scores: dict[str, float],
    ) -> None:
        with self.conn:
            self.conn.execute(
                """INSERT OR REPLACE INTO scored
                   (message_id, channel_id, posted_at, scored_at, route, scores_json)
                   VALUES (?, ?, ?, ?, ?, ?)""",
                (message_id, channel_id, ts(posted_at), ts(scored_at), route, json.dumps(scores)),
            )

    def get(self, message_id: int) -> ScoredRow | None:
        row = self.conn.execute(
            "SELECT * FROM scored WHERE message_id = ?", (message_id,)
        ).fetchone()
        if row is None:
            return None
        posted, scored = dt(row["posted_at"]), dt(row["scored_at"])
        if posted is None or scored is None:
            raise ValueError(f"scored {message_id}: missing times")
        return ScoredRow(
            row["message_id"],
            row["channel_id"],
            posted,
            scored,
            row["route"],
            json.loads(row["scores_json"]),
        )

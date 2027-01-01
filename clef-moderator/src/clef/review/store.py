"""SQLite storage for flags and the decision log (schema in ``clef.db``)."""

from __future__ import annotations

import json
import sqlite3
from datetime import datetime, timedelta
from pathlib import Path

from ..db import connect, dt, ts
from ..policy import Band, Flag, Route
from .model import Action, Attempt, NewFlag, Outcome, StoredFlag


def _flags_json(flags: tuple[Flag, ...]) -> str:
    return json.dumps(
        [{"category": f.category, "band": f.band.value, "value": f.value} for f in flags]
    )


def _flags_from_json(raw: str) -> tuple[Flag, ...]:
    return tuple(Flag(f["category"], Band(f["band"]), float(f["value"])) for f in json.loads(raw))


class ReviewStore:
    def __init__(self, path: Path, conn: sqlite3.Connection | None = None) -> None:
        self.path = path
        self.conn = conn if conn is not None else connect(path)

    def close(self) -> None:
        self.conn.close()

    def add_flag(self, new: NewFlag) -> int:
        """Store a flag; adding the same message again returns the first flag's id."""
        if new.decision.route is Route.LOG_ONLY:
            raise ValueError("a log_only decision is not a flag")
        with self.conn:
            self.conn.execute(
                """INSERT OR IGNORE INTO flags (dedupe_key, message_id, guild_id, channel_id,
                   author_id, jump_url, text, posted_at, scored_at, route, flags_json, source)
                   VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)""",
                (
                    new.dedupe_key,
                    new.message_id,
                    new.guild_id,
                    new.channel_id,
                    new.author_id,
                    new.jump_url,
                    new.text,
                    ts(new.posted_at),
                    ts(new.scored_at),
                    new.decision.route.value,
                    _flags_json(new.decision.flags),
                    new.source,
                ),
            )
        row = self.conn.execute(
            "SELECT flag_id FROM flags WHERE dedupe_key = ?", (new.dedupe_key,)
        ).fetchone()
        return int(row["flag_id"])

    def _row(self, row: sqlite3.Row) -> StoredFlag:
        posted, scored = dt(row["posted_at"]), dt(row["scored_at"])
        if posted is None or scored is None:
            raise ValueError(f"flag {row['flag_id']}: missing times")
        return StoredFlag(
            flag_id=row["flag_id"],
            message_id=row["message_id"],
            guild_id=row["guild_id"],
            channel_id=row["channel_id"],
            author_id=row["author_id"],
            jump_url=row["jump_url"],
            text=row["text"],
            posted_at=posted,
            scored_at=scored,
            route=Route(row["route"]),
            flags=_flags_from_json(row["flags_json"]),
            source=row["source"],
            card_message_id=row["card_message_id"],
            decision=Action(row["decision"]) if row["decision"] else None,
            decided_by=row["decided_by"],
            decided_at=dt(row["decided_at"]),
        )

    def get(self, flag_id: int) -> StoredFlag | None:
        row = self.conn.execute("SELECT * FROM flags WHERE flag_id = ?", (flag_id,)).fetchone()
        return self._row(row) if row else None

    def unposted(self) -> list[StoredFlag]:
        """Flags without a card yet: self-harm first, then oldest first."""
        rows = self.conn.execute(
            """SELECT * FROM flags WHERE card_message_id IS NULL
               ORDER BY route != 'owner_ping', flag_id"""
        ).fetchall()
        return [self._row(r) for r in rows]

    def set_card_message(
        self, flag_id: int, card_message_id: int, at: datetime | None = None
    ) -> None:
        posted = ts(at) if at is not None else None
        with self.conn:
            self.conn.execute(
                "UPDATE flags SET card_message_id = ?, card_posted_at = ? WHERE flag_id = ?",
                (card_message_id, posted, flag_id),
            )

    def has_owner_ping(self, message_id: int) -> bool:
        row = self.conn.execute(
            "SELECT 1 FROM flags WHERE message_id = ? AND route = 'owner_ping'", (message_id,)
        ).fetchone()
        return row is not None

    def has_flag(self, message_id: int) -> bool:
        """Any flag for this message, whatever its route or source."""
        row = self.conn.execute(
            "SELECT 1 FROM flags WHERE message_id = ?", (message_id,)
        ).fetchone()
        return row is not None

    def due_reminders(
        self, now: datetime, after: timedelta, max_reminders: int
    ) -> list[tuple[StoredFlag, int]]:
        """Open self-harm flags whose card (or last reminder) is older than ``after``.

        Returns each flag with its card message id. At most ``max_reminders`` each.
        """
        rows = self.conn.execute(
            """SELECT * FROM flags WHERE route = 'owner_ping' AND decision IS NULL
               AND card_message_id IS NOT NULL AND reminders_sent < ? ORDER BY flag_id""",
            (max_reminders,),
        ).fetchall()
        due = []
        for row in rows:
            since = dt(row["last_reminded_at"]) or dt(row["card_posted_at"])
            if since is not None and now - since >= after:
                due.append((self._row(row), int(row["card_message_id"])))
        return due

    def mark_reminded(self, flag_id: int, at: datetime) -> None:
        with self.conn:
            self.conn.execute(
                """UPDATE flags SET reminders_sent = reminders_sent + 1, last_reminded_at = ?
                   WHERE flag_id = ?""",
                (ts(at), flag_id),
            )

    def record_decision(self, flag_id: int, actor_id: int, action: Action, at: datetime) -> Outcome:
        """First decision wins. Authorisation is the caller's job (ReviewService)."""
        with self.conn:
            cursor = self.conn.execute(
                """UPDATE flags SET decision = ?, decided_by = ?, decided_at = ?
                   WHERE flag_id = ? AND decision IS NULL""",
                (action.value, actor_id, ts(at), flag_id),
            )
        if cursor.rowcount == 1:
            return Outcome.RECORDED
        return Outcome.ALREADY_DECIDED if self.get(flag_id) else Outcome.UNKNOWN_FLAG

    def log_attempt(
        self, flag_id: int, actor_id: int, action: Action, outcome: Outcome, at: datetime
    ) -> None:
        with self.conn:
            self.conn.execute(
                """INSERT INTO decision_attempts (flag_id, actor_id, action, outcome, at)
                   VALUES (?, ?, ?, ?, ?)""",
                (flag_id, actor_id, action.value, outcome.value, ts(at)),
            )

    def attempts(self, flag_id: int) -> list[Attempt]:
        rows = self.conn.execute(
            "SELECT * FROM decision_attempts WHERE flag_id = ? ORDER BY id", (flag_id,)
        ).fetchall()
        return [
            Attempt(r["flag_id"], r["actor_id"], Action(r["action"]), Outcome(r["outcome"]), at)
            for r in rows
            if (at := dt(r["at"])) is not None
        ]

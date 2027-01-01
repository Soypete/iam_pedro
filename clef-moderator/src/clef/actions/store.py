"""The action log: what was tried, what Kei said, what happened, and any undo."""

from __future__ import annotations

import json
import sqlite3
from dataclasses import dataclass
from datetime import datetime, timedelta

from ..db import dt, ts
from ..review.cards import ActionNote
from .kei import AuthzResult
from .model import ActionKind, PlannedAction
from .plan import PriorLikely

OUTCOMES = ("done", "denied", "refused", "failed")
STARTED = "started"
"""The row before the Discord call: the try happened, the result is not known yet."""


@dataclass(frozen=True)
class LoggedAction:
    action_id: int
    flag_id: int
    kind: ActionKind
    category: str
    guild_id: int
    channel_id: int
    message_id: int
    user_id: int
    duration_s: int
    reason: str
    outcome: str
    kei_span_id: str | None
    kei_reason: str | None
    reply_id: int | None
    undo_of: int | None
    undone_by: int | None
    at: datetime
    undo_kei_reason: str | None = None


def action_note(logged: LoggedAction) -> ActionNote:
    """One line for the card: what was tried, the outcome, and Kei's span id."""
    what = logged.kind.value
    if logged.kind is ActionKind.TIMEOUT:
        hours = logged.duration_s / 3600
        what = f"timeout {hours:g} h"
    if logged.outcome == STARTED:
        # A crash between the Discord call and the result: the bot does not know
        # whether the action happened, so it shows it as unknown and offers no Undo.
        text = f"{what}: started, result unknown, check the member in Discord"
        return ActionNote(logged.action_id, text, acted=False, undoable=False)
    acted = logged.outcome == "done"
    span = f"Kei span {logged.kei_span_id}" if logged.kei_span_id else "Kei not asked"
    text = f"{what}: {logged.outcome} ({logged.kei_reason or '-'}; {span})"
    if logged.undone_by is not None:
        text += f"; undone (action {logged.undone_by})"
        if logged.undo_kei_reason and logged.undo_kei_reason.startswith("without_permit:"):
            reason = logged.undo_kei_reason.removeprefix("without_permit:")
            text += f"; done without a permit ({reason})"
    undoable = acted and logged.undone_by is None
    return ActionNote(logged.action_id, text, acted, undoable)


class ActionLog:
    def __init__(self, conn: sqlite3.Connection) -> None:
        self.conn = conn

    def record(
        self,
        action: PlannedAction,
        outcome: str,
        at: datetime,
        authz: AuthzResult | None = None,
        *,
        reply_id: int | None = None,
        undo_of: int | None = None,
        actor_id: int | None = None,
    ) -> int:
        if outcome not in OUTCOMES:
            raise ValueError(outcome)
        with self.conn:
            cur = self.conn.execute(
                """INSERT INTO actions (flag_id, kind, category, guild_id, channel_id, message_id,
                   user_id, duration_s, reason, outcome, kei_span_id, kei_session_id, kei_reason,
                   kei_policy_id, reply_id, undo_of, actor_id, at)
                   VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)""",
                (
                    action.flag_id,
                    action.kind.value,
                    action.category,
                    action.guild_id,
                    action.channel_id,
                    action.message_id,
                    action.user_id,
                    action.duration_s,
                    action.reason,
                    outcome,
                    authz.span_id if authz else None,
                    authz.session_id if authz else None,
                    authz.reason if authz else None,
                    authz.policy_id if authz else None,
                    reply_id,
                    undo_of,
                    actor_id,
                    ts(at),
                ),
            )
            action_id = int(cur.lastrowid or 0)
            if undo_of is not None and outcome == "done":
                self.conn.execute(
                    "UPDATE actions SET undone_by = ? WHERE action_id = ?", (action_id, undo_of)
                )
        return action_id

    def start(
        self,
        action: PlannedAction,
        at: datetime,
        authz: AuthzResult | None = None,
        *,
        undo_of: int | None = None,
        actor_id: int | None = None,
    ) -> int:
        """The row before the Discord call: a crash in between must not look like "never tried"."""
        with self.conn:
            cur = self.conn.execute(
                """INSERT INTO actions (flag_id, kind, category, guild_id, channel_id, message_id,
                   user_id, duration_s, reason, outcome, kei_span_id, kei_session_id, kei_reason,
                   kei_policy_id, undo_of, actor_id, at)
                   VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)""",
                (
                    action.flag_id,
                    action.kind.value,
                    action.category,
                    action.guild_id,
                    action.channel_id,
                    action.message_id,
                    action.user_id,
                    action.duration_s,
                    action.reason,
                    STARTED,
                    authz.span_id if authz else None,
                    authz.session_id if authz else None,
                    authz.reason if authz else None,
                    authz.policy_id if authz else None,
                    undo_of,
                    actor_id,
                    ts(at),
                ),
            )
            return int(cur.lastrowid or 0)

    def finish(
        self,
        action_id: int,
        outcome: str,
        *,
        reply_id: int | None = None,
        undo_of: int | None = None,
    ) -> int:
        """The result of a started try: the same row, updated. Never a second row."""
        if outcome not in OUTCOMES:
            raise ValueError(outcome)
        with self.conn:
            self.conn.execute(
                "UPDATE actions SET outcome = ?, reply_id = ? WHERE action_id = ?",
                (outcome, reply_id, action_id),
            )
            if undo_of is not None and outcome == "done":
                self.conn.execute(
                    "UPDATE actions SET undone_by = ? WHERE action_id = ?", (action_id, undo_of)
                )
        return action_id

    def _row(self, row: sqlite3.Row) -> LoggedAction:
        at = dt(row["at"])
        assert at is not None
        undo = (
            self.conn.execute(
                "SELECT kei_reason FROM actions WHERE action_id = ?", (row["undone_by"],)
            ).fetchone()
            if row["undone_by"] is not None
            else None
        )
        return LoggedAction(
            action_id=row["action_id"],
            flag_id=row["flag_id"],
            kind=ActionKind(row["kind"]),
            category=row["category"],
            guild_id=row["guild_id"],
            channel_id=row["channel_id"],
            message_id=row["message_id"],
            user_id=row["user_id"],
            duration_s=row["duration_s"],
            reason=row["reason"],
            outcome=row["outcome"],
            kei_span_id=row["kei_span_id"],
            kei_reason=row["kei_reason"],
            reply_id=row["reply_id"],
            undo_of=row["undo_of"],
            undone_by=row["undone_by"],
            at=at,
            undo_kei_reason=undo["kei_reason"] if undo else None,
        )

    def has_started_undo(self, action_id: int) -> bool:
        return (
            self.conn.execute(
                "SELECT 1 FROM actions WHERE undo_of = ? AND outcome = 'started'", (action_id,)
            ).fetchone()
            is not None
        )

    def get(self, action_id: int) -> LoggedAction | None:
        row = self.conn.execute(
            "SELECT * FROM actions WHERE action_id = ?", (action_id,)
        ).fetchone()
        return self._row(row) if row else None

    def for_flag(self, flag_id: int) -> LoggedAction | None:
        """The automatic action tried for a flag (not its undo), if any."""
        row = self.conn.execute(
            "SELECT * FROM actions WHERE flag_id = ? AND undo_of IS NULL", (flag_id,)
        ).fetchone()
        return self._row(row) if row else None

    def last_warning_at(self, user_id: int) -> datetime | None:
        row = self.conn.execute(
            """SELECT max(at) AS at FROM actions
               WHERE user_id = ? AND kind = 'warn' AND outcome = 'done'""",
            (user_id,),
        ).fetchone()
        return dt(row["at"]) if row and row["at"] else None

    def counts(self) -> dict[tuple[str, str, str], int]:
        """(kind, category, outcome) -> count, for /metrics."""
        rows = self.conn.execute(
            "SELECT kind, category, outcome, count(*) AS n FROM actions GROUP BY 1, 2, 3"
        ).fetchall()
        return {(r["kind"], r["category"], r["outcome"]): int(r["n"]) for r in rows}


def prior_likely_flags(conn: sqlite3.Connection) -> PriorLikely:
    """Count a user's earlier flags with a "likely" band in a category, from the flags table."""

    def count(
        user_id: int, category: str, within_s: int, before_flag_id: int, now: datetime
    ) -> int:
        rows = conn.execute(
            """SELECT flags_json FROM flags
               WHERE author_id = ? AND flag_id < ? AND scored_at >= ?""",
            (user_id, before_flag_id, ts(now - timedelta(seconds=within_s))),
        ).fetchall()
        return sum(
            1
            for r in rows
            if any(
                f.get("category") == category and f.get("band") == "likely"
                for f in json.loads(r["flags_json"])
            )
        )

    return count

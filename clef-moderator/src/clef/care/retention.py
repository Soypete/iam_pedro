"""Check the retention rule holds, and read the record of purge runs.

``audit_retention`` lists any text kept longer than the rule allows: a decided
flag's text past decision + ``retention_days``, or a message still waiting in the
queue after ``retention_days``. ``clef-purge --check`` prints it.
"""

from __future__ import annotations

import sqlite3
from dataclasses import dataclass
from datetime import datetime, timedelta

from ..db import dt, ts


@dataclass(frozen=True)
class PurgeRun:
    at: datetime
    flag_texts_deleted: int
    jobs_expired: int
    cards_pending: int = 0


def audit_retention(conn: sqlite3.Connection, *, now: datetime, retention_days: int) -> list[str]:
    cutoff = ts(now - timedelta(days=retention_days))
    problems = [
        f"flag {row['flag_id']}: text kept more than {retention_days} days after the decision"
        f" ({row['decided_at']})"
        for row in conn.execute(
            """SELECT flag_id, decided_at FROM flags WHERE text IS NOT NULL
               AND decided_at IS NOT NULL AND decided_at <= ? ORDER BY flag_id""",
            (cutoff,),
        )
    ]
    problems += [
        f"message {row['message_id']}: text waiting in the queue since {row['enqueued_at']}"
        for row in conn.execute(
            "SELECT message_id, enqueued_at FROM jobs WHERE enqueued_at <= ? ORDER BY seq",
            (cutoff,),
        )
    ]
    problems += [
        f"flag {row['flag_id']}: Discord card cleanup pending"
        for row in conn.execute(
            "SELECT flag_id FROM flags WHERE text IS NULL AND text_deleted_at IS NOT NULL "
            "AND card_message_id IS NOT NULL AND card_text_cleared_at IS NULL ORDER BY flag_id"
        )
    ]
    return problems


def purge_runs(conn: sqlite3.Connection) -> list[PurgeRun]:
    runs = []
    for row in conn.execute("SELECT * FROM purge_runs ORDER BY id"):
        at = dt(row["at"])
        if at is not None:
            runs.append(
                PurgeRun(at, row["flag_texts_deleted"], row["jobs_expired"], row["cards_pending"])
            )
    return runs

"""``clef-purge``: apply the retention rule.

- A flag's text is deleted ``retention_days`` after the decision. The decision,
  ids and scores stay. Undecided flags keep their text.
- A job still waiting after ``retention_days`` is dropped: its text is deleted
  and the score log records it as ``expired``.

The bot runs this once a day; you can also run it by hand. Each run is recorded
in ``purge_runs``. ``clef-purge --check`` only checks, and exits 1 if any text
is overdue.
"""

from __future__ import annotations

import argparse
import sqlite3
import sys
from collections.abc import Sequence
from dataclasses import dataclass
from datetime import UTC, datetime, timedelta
from pathlib import Path

from ..bot.config import ConfigError, load_config
from ..care.retention import audit_retention
from ..db import connect, ts


@dataclass(frozen=True)
class PurgeReport:
    flag_texts_deleted: int
    jobs_expired: int

    def render(self) -> str:
        return (
            f"deleted text of {self.flag_texts_deleted} flag(s), expired {self.jobs_expired} job(s)"
        )


def purge(conn: sqlite3.Connection, *, now: datetime, retention_days: int) -> PurgeReport:
    cutoff = ts(now - timedelta(days=retention_days))
    with conn:
        flags = conn.execute(
            """UPDATE flags SET text = NULL, text_deleted_at = ?
               WHERE text IS NOT NULL AND decided_at IS NOT NULL AND decided_at <= ?""",
            (ts(now), cutoff),
        ).rowcount
        conn.execute(
            """INSERT OR REPLACE INTO scored
               (message_id, channel_id, posted_at, scored_at, route, scores_json)
               SELECT message_id, channel_id, posted_at, ?, 'expired', '{}'
               FROM jobs WHERE enqueued_at <= ?""",
            (ts(now), cutoff),
        )
        jobs = conn.execute("DELETE FROM jobs WHERE enqueued_at <= ?", (cutoff,)).rowcount
        conn.execute(
            "INSERT INTO purge_runs (at, flag_texts_deleted, jobs_expired) VALUES (?, ?, ?)",
            (ts(now), flags, jobs),
        )
    return PurgeReport(flags, jobs)


def main(argv: Sequence[str] | None = None) -> int:
    parser = argparse.ArgumentParser(prog="clef-purge", description=__doc__)
    parser.add_argument("--config", type=Path, required=True)
    parser.add_argument(
        "--check", action="store_true", help="only check the rule holds; exit 1 if not"
    )
    args = parser.parse_args(argv)
    try:
        config = load_config(args.config)
    except (ConfigError, OSError) as err:
        print(f"clef-purge: {err}", file=sys.stderr)
        return 2
    conn = connect(config.database)
    now = datetime.now(UTC)
    try:
        if args.check:
            problems = audit_retention(conn, now=now, retention_days=config.retention_days)
            for problem in problems:
                print(problem)
            print("retention ok" if not problems else f"{len(problems)} problem(s); run clef-purge")
            return 1 if problems else 0
        report = purge(conn, now=now, retention_days=config.retention_days)
    finally:
        conn.close()
    print(report.render())
    return 0


if __name__ == "__main__":
    raise SystemExit(main())

"""``clef-drift``: a weekly report from the decision log, to see when things drift.

    uv run --frozen clef-drift --config bot.json [--weeks 4]

For each week (Monday to Sunday, UTC): messages scored, flags, flags per 1,000
messages, flags still open, and per category how many flags the owner approved
(Approve or Handled) or dismissed (Dismiss or Not self-harm). It warns when a
category's approve rate falls, when many unflagged messages score just under a
cut, and when a self-harm flag is still open. It reads ids, scores and
decisions only; the log holds no message text for it to show.
"""

from __future__ import annotations

import argparse
import json
import sqlite3
import sys
from collections.abc import Sequence
from dataclasses import dataclass, field
from datetime import UTC, date, datetime, timedelta
from pathlib import Path

from ..bot.config import ConfigError, load_config
from ..db import connect, ts
from ..policy import Policy, load_policy

APPROVED = {"approve", "handled"}
DISMISSED = {"dismiss", "not_self_harm"}
FLAG_ROUTES = ("review", "owner_ping")
SCORED_ROUTES = ("log_only", *FLAG_ROUTES)
RATE_DROP = 0.20
MIN_DECISIONS = 5
NEAR_MISS_BAND = 0.10
NEAR_MISS_SHARE = 0.20
MIN_NEAR_MISSES = 5


@dataclass
class CategoryWeek:
    flags: int = 0
    approved: int = 0
    dismissed: int = 0

    @property
    def decided(self) -> int:
        return self.approved + self.dismissed

    @property
    def approve_rate(self) -> float | None:
        return self.approved / self.decided if self.decided else None


@dataclass
class Week:
    start: date
    scored: int = 0
    flags: int = 0
    open_flags: int = 0
    categories: dict[str, CategoryWeek] = field(default_factory=dict)
    near_misses: dict[str, int] = field(default_factory=dict)
    unflagged: int = 0

    @property
    def per_1000(self) -> float | None:
        return round(1000 * self.flags / self.scored, 1) if self.scored else None


@dataclass(frozen=True)
class Drift:
    weeks: tuple[Week, ...]
    warnings: tuple[str, ...]


def week_start(moment: datetime) -> date:
    day = moment.astimezone(UTC).date()
    return day - timedelta(days=day.weekday())


def _week_bounds(start: date) -> tuple[str, str]:
    begin = datetime(start.year, start.month, start.day, tzinfo=UTC)
    return ts(begin), ts(begin + timedelta(days=7))


def _fill_week(conn: sqlite3.Connection, week: Week, policy: Policy) -> None:
    lo, hi = _week_bounds(week.start)
    marks = ",".join("?" for _ in SCORED_ROUTES)
    rows = conn.execute(
        f"SELECT route, scores_json FROM scored WHERE scored_at >= ? AND scored_at < ? "  # noqa: S608
        f"AND route IN ({marks})",
        (lo, hi, *SCORED_ROUTES),
    ).fetchall()
    week.scored = len(rows)
    for row in rows:
        if row["route"] != "log_only":
            continue
        week.unflagged += 1
        scores = json.loads(row["scores_json"])
        for name, rule in policy.categories.items():
            score = scores.get(rule.question)
            if (
                isinstance(score, int | float)
                and rule.needs_human - NEAR_MISS_BAND <= score < rule.needs_human
            ):
                week.near_misses[name] = week.near_misses.get(name, 0) + 1
    for row in conn.execute(
        "SELECT flags_json, decision FROM flags WHERE scored_at >= ? AND scored_at < ?", (lo, hi)
    ):
        week.flags += 1
        week.open_flags += row["decision"] is None
        for category in dict.fromkeys(f["category"] for f in json.loads(row["flags_json"])):
            stats = week.categories.setdefault(category, CategoryWeek())
            stats.flags += 1
            stats.approved += row["decision"] in APPROVED
            stats.dismissed += row["decision"] in DISMISSED


def _warnings(conn: sqlite3.Connection, weeks: Sequence[Week]) -> list[str]:
    warnings: list[str] = []
    if len(weeks) >= 2:
        before, latest = weeks[-2], weeks[-1]
        for name, now in sorted(latest.categories.items()):
            prev = before.categories.get(name)
            if prev is None or prev.decided < MIN_DECISIONS or now.decided < MIN_DECISIONS:
                continue
            before_rate, now_rate = prev.approve_rate, now.approve_rate
            if before_rate is None or now_rate is None:
                continue
            if before_rate - now_rate >= RATE_DROP:
                warnings.append(
                    f"{name}: approve rate fell from {before_rate:.2f} to "
                    f"{now_rate:.2f}; check the question wording or raise the cut"
                )
    if weeks:
        latest = weeks[-1]
        for name, count in sorted(latest.near_misses.items()):
            if count >= MIN_NEAR_MISSES and count / max(latest.unflagged, 1) >= NEAR_MISS_SHARE:
                warnings.append(
                    f"{name}: {count} of {latest.unflagged} unflagged messages scored within "
                    f"{NEAR_MISS_BAND:.2f} under the cut; look at a few (by id) before changing it"
                )
    open_self_harm = conn.execute(
        "SELECT COUNT(*) FROM flags WHERE route = 'owner_ping' AND decision IS NULL"
    ).fetchone()[0]
    if open_self_harm:
        noun = "flag is" if open_self_harm == 1 else "flags are"
        warnings.append(f"{open_self_harm} self-harm {noun} still open")
    return warnings


def build_drift(conn: sqlite3.Connection, policy: Policy, *, now: datetime, weeks: int) -> Drift:
    latest = week_start(now)
    starts = [latest - timedelta(weeks=n) for n in range(weeks - 1, -1, -1)]
    filled = []
    for start in starts:
        week = Week(start)
        _fill_week(conn, week, policy)
        filled.append(week)
    return Drift(tuple(filled), tuple(_warnings(conn, filled)))


def _rate(value: float | None) -> str:
    return "-" if value is None else f"{value:.2f}"


def render_drift(drift: Drift) -> str:
    out = [
        "# Clef drift report",
        "",
        "From the decision log: ids, scores and decisions only (it holds no message text).",
        "",
    ]
    if not any(w.scored or w.flags for w in drift.weeks):
        return "\n".join([*out, "nothing scored yet in these weeks", ""])
    out += ["| week of | scored | flags | per 1,000 | open |", "|---|---|---|---|---|"]
    for w in drift.weeks:
        per = "-" if w.per_1000 is None else f"{w.per_1000}"
        out.append(f"| {w.start.isoformat()} | {w.scored} | {w.flags} | {per} | {w.open_flags} |")
    out += [
        "",
        "## Per category",
        "",
        "| category | week of | flags | decided | approved | dismissed | approve rate |",
        "|---|---|---|---|---|---|---|",
    ]
    names = sorted({name for w in drift.weeks for name in w.categories})
    for name in names:
        for w in drift.weeks:
            c = w.categories.get(name)
            if c is not None:
                out.append(
                    f"| {name} | {w.start.isoformat()} | {c.flags} | {c.decided} | {c.approved} "
                    f"| {c.dismissed} | {_rate(c.approve_rate)} |"
                )
    out += ["", "## Warnings", ""]
    out += [f"- {w}" for w in drift.warnings] or ["- none"]
    return "\n".join(out) + "\n"


def main(argv: Sequence[str] | None = None) -> int:
    from ..bot.__main__ import POLICY

    parser = argparse.ArgumentParser(prog="clef-drift", description=__doc__)
    parser.add_argument("--config", type=Path, required=True)
    parser.add_argument("--weeks", type=int, default=4)
    parser.add_argument("--now", type=datetime.fromisoformat, help="report as of (ISO time)")
    parser.add_argument("--policy", type=Path, default=POLICY)
    args = parser.parse_args(argv)
    if not 1 <= args.weeks <= 52:
        parser.error("--weeks must be 1 to 52")
    try:
        config = load_config(args.config)
        policy = load_policy(args.policy)
    except (ConfigError, ValueError, OSError) as err:
        print(f"clef-drift: {err}", file=sys.stderr)
        return 2
    now = args.now or datetime.now(UTC)
    if now.tzinfo is None:
        now = now.replace(tzinfo=UTC)
    conn = connect(config.database)
    try:
        print(render_drift(build_drift(conn, policy, now=now, weeks=args.weeks)), end="")
    finally:
        conn.close()
    return 0


if __name__ == "__main__":
    raise SystemExit(main())

"""Chapter 8: a weekly drift report built from the owner's own decisions."""

import json
from datetime import UTC, datetime, timedelta
from pathlib import Path

import pytest

from clef.care.drift import build_drift, main, render_drift
from clef.db import connect
from clef.policy import load_policy
from clef.review.model import Action
from clef.review.store import ReviewStore
from clef.scoring.queue import ScoreLog

from .helpers import BOT_EXAMPLE_CONFIG, OWNER_USER_ID, POLICY_V3, load_json
from .review_helpers import flag_for

NOW = datetime(2026, 11, 25, 12, 0, 0, tzinfo=UTC)  # a Wednesday
THIS_WEEK = NOW - timedelta(days=1)
LAST_WEEK = NOW - timedelta(days=8)


def _seed(tmp_path: Path) -> ReviewStore:
    conn = connect(tmp_path / "m.db")
    review = ReviewStore(tmp_path / "m.db", conn)
    log = ScoreLog(conn)
    mid = 1

    def add(when: datetime, set_id: str, action: Action | None, n: int = 1) -> None:
        nonlocal mid
        for _ in range(n):
            new = flag_for(set_id, message_id=mid)
            flag_id = review.add_flag(type(new)(**{**new.__dict__, "scored_at": when}))
            log.record(mid, 1, when, when, new.decision.route.value, {"scam": 0.9})
            if action is not None:
                review.record_decision(flag_id, OWNER_USER_ID, action, when)
            mid += 1

    def unflagged(when: datetime, n: int, scam: float) -> None:
        nonlocal mid
        for _ in range(n):
            log.record(mid, 1, when, when, "log_only", {"scam": scam, "harassment": 0.02})
            mid += 1

    # Last week: 5 scam flags, all approved. This week: 5 scam flags, 1 approved.
    add(LAST_WEEK, "sc-01", Action.APPROVE, 5)
    add(THIS_WEEK, "sc-01", Action.APPROVE, 1)
    add(THIS_WEEK, "sc-01", Action.DISMISS, 4)
    add(THIS_WEEK, "sh-01", None)  # open self-harm flag
    unflagged(LAST_WEEK, 95, 0.05)
    unflagged(THIS_WEEK, 90, 0.45)  # many near misses under the 0.50 scam cut
    return review


def test_weekly_counts_rates_and_open_flags(tmp_path: Path) -> None:
    review = _seed(tmp_path)
    drift = build_drift(review.conn, load_policy(POLICY_V3), now=NOW, weeks=2)
    last, this = drift.weeks
    assert last.start.isoformat() == "2026-11-16"
    assert this.start.isoformat() == "2026-11-23"
    assert (last.scored, last.flags) == (100, 5)
    assert (this.scored, this.flags) == (96, 6)
    assert last.per_1000 == 50.0
    assert last.categories["scam"].approve_rate == 1.0
    assert this.categories["scam"].approve_rate == 0.2
    assert this.open_flags == 1


def test_warnings_for_a_falling_approve_rate_and_near_misses(tmp_path: Path) -> None:
    review = _seed(tmp_path)
    drift = build_drift(review.conn, load_policy(POLICY_V3), now=NOW, weeks=2)
    text = " ".join(drift.warnings)
    assert "scam: approve rate fell from 1.00 to 0.20" in text
    assert "scam: 90 of 90 unflagged messages scored within 0.10 under the cut" in text
    assert "1 self-harm flag is still open" in text


def test_the_markdown_report(tmp_path: Path) -> None:
    review = _seed(tmp_path)
    text = render_drift(build_drift(review.conn, load_policy(POLICY_V3), now=NOW, weeks=2))
    assert "| week of | scored | flags | per 1,000 | open |" in text
    assert "| 2026-11-23 | 96 | 6 | 62.5 | 1 |" in text
    assert "| scam | 2026-11-23 | 5 | 5 | 1 | 4 | 0.20 |" in text
    assert "## Warnings" in text


def test_an_empty_database_says_so(tmp_path: Path) -> None:
    conn = connect(tmp_path / "m.db")
    drift = build_drift(conn, load_policy(POLICY_V3), now=NOW, weeks=4)
    assert "nothing scored yet" in render_drift(drift)


def test_clef_drift_cli(tmp_path: Path, capsys: pytest.CaptureFixture[str]) -> None:
    _seed(tmp_path).conn.close()
    doc = load_json(BOT_EXAMPLE_CONFIG)
    doc["database"] = str(tmp_path / "m.db")
    path = tmp_path / "bot.json"
    path.write_text(json.dumps(doc), encoding="utf-8")
    assert main(["--config", str(path), "--weeks", "2", "--now", NOW.isoformat()]) == 0
    out = capsys.readouterr().out
    assert "# Clef drift report" in out
    assert "message text" in out  # says it holds none

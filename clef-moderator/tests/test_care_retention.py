"""Chapter 8: retention you can check, and a record of every purge."""

import json
from datetime import UTC, datetime, timedelta
from pathlib import Path

import pytest

from clef.care.retention import audit_retention, purge_runs
from clef.db import connect
from clef.review.model import Action
from clef.review.store import ReviewStore
from clef.scoring.purge import main, purge
from clef.scoring.queue import SqliteQueue

from .helpers import BOT_EXAMPLE_CONFIG, OWNER_USER_ID, load_json
from .review_helpers import flag_for
from .test_queue_store import TOPIC, _msg

T0 = datetime(2026, 11, 23, 12, 0, 0, tzinfo=UTC)


def _rig(tmp_path: Path) -> tuple[ReviewStore, SqliteQueue]:
    conn = connect(tmp_path / "m.db")
    return ReviewStore(tmp_path / "m.db", conn), SqliteQueue(conn, 10, clock=lambda: T0)


def test_a_clean_database_passes(tmp_path: Path) -> None:
    review, _ = _rig(tmp_path)
    review.add_flag(flag_for("sc-01"))  # undecided: its text may stay
    assert audit_retention(review.conn, now=T0 + timedelta(days=90), retention_days=30) == []


def test_audit_finds_text_kept_too_long_and_purge_fixes_it(tmp_path: Path) -> None:
    review, queue = _rig(tmp_path)
    flag_id = review.add_flag(flag_for("sc-01"))
    review.record_decision(flag_id, OWNER_USER_ID, Action.APPROVE, T0)
    queue.put(_msg(7), TOPIC)
    now = T0 + timedelta(days=31)
    problems = audit_retention(review.conn, now=now, retention_days=30)
    assert len(problems) == 2
    assert any(f"flag {flag_id}" in p for p in problems)
    assert any("message 7" in p for p in problems)
    purge(review.conn, now=now, retention_days=30)
    assert audit_retention(review.conn, now=now, retention_days=30) == []


def test_every_purge_run_is_recorded(tmp_path: Path) -> None:
    review, _ = _rig(tmp_path)
    flag_id = review.add_flag(flag_for("sc-01"))
    review.record_decision(flag_id, OWNER_USER_ID, Action.APPROVE, T0)
    purge(review.conn, now=T0 + timedelta(days=31), retention_days=30)
    purge(review.conn, now=T0 + timedelta(days=32), retention_days=30)
    runs = purge_runs(review.conn)
    assert [(r.flag_texts_deleted, r.jobs_expired) for r in runs] == [(1, 0), (0, 0)]
    assert runs[0].at == T0 + timedelta(days=31)


def _config(tmp_path: Path) -> Path:
    doc = load_json(BOT_EXAMPLE_CONFIG)
    doc["database"] = str(tmp_path / "m.db")
    path = tmp_path / "bot.json"
    path.write_text(json.dumps(doc), encoding="utf-8")
    return path


def test_clef_purge_check_exits_1_when_text_is_overdue(
    tmp_path: Path, capsys: pytest.CaptureFixture[str]
) -> None:
    review, _ = _rig(tmp_path)
    flag_id = review.add_flag(flag_for("sc-01"))
    review.record_decision(flag_id, OWNER_USER_ID, Action.APPROVE, T0 - timedelta(days=400))
    review.conn.close()
    config = _config(tmp_path)
    assert main(["--config", str(config), "--check"]) == 1
    assert f"flag {flag_id}" in capsys.readouterr().out
    assert main(["--config", str(config)]) == 0  # purge
    assert main(["--config", str(config), "--check"]) == 0
    assert "retention ok" in capsys.readouterr().out

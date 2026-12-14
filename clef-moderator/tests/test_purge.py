"""Chapter 5: retention. Flagged text lives until the decision plus 30 days."""

import json
from pathlib import Path

import pytest

from clef.db import connect
from clef.review.model import Action
from clef.review.store import ReviewStore
from clef.scoring.purge import main, purge
from clef.scoring.queue import ScoreLog, SqliteQueue

from .helpers import BOT_EXAMPLE_CONFIG, OWNER_USER_ID, load_json
from .review_helpers import flag_for
from .scoring_helpers import T0, days
from .test_queue_store import TOPIC, _msg


def _rig(tmp_path: Path) -> tuple[ReviewStore, SqliteQueue, ScoreLog]:
    conn = connect(tmp_path / "m.db")
    return (
        ReviewStore(tmp_path / "m.db", conn),
        SqliteQueue(conn, max_size=10, clock=lambda: T0),
        ScoreLog(conn),
    )


def test_text_of_a_flag_decided_over_30_days_ago_is_deleted(tmp_path: Path) -> None:
    review, _, _ = _rig(tmp_path)
    old = review.add_flag(flag_for("sc-01", message_id=1))
    recent = review.add_flag(flag_for("sc-02", message_id=2))
    open_ = review.add_flag(flag_for("sh-01", message_id=3))
    review.record_decision(old, OWNER_USER_ID, Action.APPROVE, T0)
    review.record_decision(recent, OWNER_USER_ID, Action.DISMISS, T0 + days(5))
    report = purge(review.conn, now=T0 + days(31), retention_days=30)
    assert report.flag_texts_deleted == 1
    gone, kept, undecided = review.get(old), review.get(recent), review.get(open_)
    assert gone is not None
    assert gone.text is None
    assert gone.decision is Action.APPROVE  # the decision stays
    assert kept is not None
    assert kept.text is not None
    assert undecided is not None
    assert undecided.text is not None  # never purged before a decision


def test_jobs_waiting_longer_than_retention_expire_without_text(tmp_path: Path) -> None:
    _, queue, log = _rig(tmp_path)
    queue.put(_msg(1), TOPIC)
    report = purge(queue.conn, now=T0 + days(31), retention_days=30)
    assert report.jobs_expired == 1
    assert queue.count() == 0
    row = log.get(1)
    assert row is not None
    assert row.route == "expired"


def test_purge_twice_changes_nothing_more(tmp_path: Path) -> None:
    review, _, _ = _rig(tmp_path)
    flag_id = review.add_flag(flag_for("sc-01"))
    review.record_decision(flag_id, OWNER_USER_ID, Action.APPROVE, T0)
    purge(review.conn, now=T0 + days(31), retention_days=30)
    again = purge(review.conn, now=T0 + days(31), retention_days=30)
    assert (again.flag_texts_deleted, again.jobs_expired) == (0, 0)


def test_clef_purge_cli(tmp_path: Path, capsys: pytest.CaptureFixture[str]) -> None:
    doc = load_json(BOT_EXAMPLE_CONFIG)
    doc["database"] = str(tmp_path / "m.db")
    path = tmp_path / "bot.json"
    path.write_text(json.dumps(doc), encoding="utf-8")
    assert main(["--config", str(path)]) == 0
    assert "deleted text of 0 flag(s), expired 0 job(s)" in capsys.readouterr().out

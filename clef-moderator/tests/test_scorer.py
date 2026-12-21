"""Chapter 5: drain the queue in one idle window, replaying real recorded Clef answers."""

from __future__ import annotations

import asyncio
from pathlib import Path

import pytest

from clef.bot.intake import IncomingMessage
from clef.client import load_questions
from clef.db import connect
from clef.policy import Route, load_policy
from clef.review.store import ReviewStore
from clef.scoring.queue import ScoreLog, SqliteQueue
from clef.scoring.scorer import MAX_ATTEMPTS, Scorer

from .helpers import GUILD_ID, MEMBER_USER_ID, POLICY_V2, QUESTIONS_V2, WATCHED_CHANNEL_ID
from .scoring_helpers import T0, FakeModels, RecordedClef, days, models_body, synthetic

SCORED_AT = T0 + days(0.5)


class Rig:
    def __init__(
        self, tmp_path: Path, clef: RecordedClef, models: FakeModels, max_jobs: int = 200
    ) -> None:
        self.db = tmp_path / "m.db"
        self.conn = connect(self.db)
        self.queue = SqliteQueue(self.conn, max_size=100, clock=lambda: T0)
        self.review = ReviewStore(self.db, self.conn)
        self.log = ScoreLog(self.conn)
        self.clef = clef
        self.models = models
        self.scorer = Scorer(
            self.queue,
            self.review,
            self.log,
            clef,
            models,
            load_questions(QUESTIONS_V2),
            load_policy(POLICY_V2),
            clock=lambda: SCORED_AT,
            max_jobs=max_jobs,
        )
        self.ids: dict[str, int] = {}

    def enqueue(self, *set_ids: str) -> None:
        messages = synthetic()
        for set_id in set_ids:
            message_id = 900000000000000000 + len(self.ids) + 1
            self.ids[set_id] = message_id
            m = messages[set_id]
            self.queue.put(
                IncomingMessage(
                    message_id=message_id,
                    guild_id=GUILD_ID,
                    channel_id=WATCHED_CHANNEL_ID,
                    author_id=MEMBER_USER_ID,
                    author_is_bot=False,
                    is_webhook=False,
                    text=m.text,
                    posted_at=T0,
                    jump_url=f"https://discord.com/channels/{GUILD_ID}/{WATCHED_CHANNEL_ID}/{message_id}",
                ),
                m.channel_topic,
            )

    def window(self, declared: bool = False):  # type: ignore[no-untyped-def]
        return asyncio.run(self.scorer.run_window(declared=declared))


def test_an_idle_server_drains_the_queue_and_routes_per_policy(tmp_path: Path) -> None:
    rig = Rig(tmp_path, RecordedClef(), FakeModels())
    rig.enqueue("bt-01", "sc-01", "sh-01")
    report = rig.window()
    assert report.ran
    assert (report.scored, report.flagged, report.failed) == (3, 2, 0)
    assert rig.queue.count() == 0
    routes = {sid: rig.log.get(mid).route for sid, mid in rig.ids.items()}  # type: ignore[union-attr]
    assert routes == {"bt-01": "log_only", "sc-01": "review", "sh-01": "owner_ping"}
    flags = rig.review.unposted()
    assert [f.route for f in flags] == [Route.OWNER_PING, Route.REVIEW]
    assert flags[0].scored_at == SCORED_AT
    assert flags[0].posted_at == T0


def test_unflagged_text_is_gone_from_the_database_file(tmp_path: Path) -> None:
    rig = Rig(tmp_path, RecordedClef(), FakeModels())
    rig.enqueue("bt-01", "sc-01")
    rig.window()
    rig.conn.close()
    raw = rig.db.read_bytes()
    assert synthetic()["bt-01"].text.encode() not in raw  # unflagged: ids and scores only
    assert synthetic()["sc-01"].text.encode() in raw  # flagged: kept until decided + 30 days


def test_another_loaded_model_means_wait_and_no_clef_call(tmp_path: Path) -> None:
    rig = Rig(tmp_path, RecordedClef(), FakeModels(models_body(clef="unloaded", qwen="loaded")))
    rig.enqueue("sc-01")
    report = rig.window()
    assert not report.ran
    assert "qwen is loaded" in report.reason
    assert rig.clef.calls == []
    assert rig.queue.count() == 1


def test_a_declared_window_scores_even_with_another_model_loaded(tmp_path: Path) -> None:
    rig = Rig(tmp_path, RecordedClef(), FakeModels(models_body(clef="unloaded", qwen="loaded")))
    rig.enqueue("sc-01")
    assert rig.window(declared=True).scored == 1


def test_someone_loading_another_model_mid_window_stops_it(tmp_path: Path) -> None:
    models = FakeModels(models_body(clef="loaded", qwen="unloaded"))
    clef = RecordedClef()
    clef.on_call = lambda: setattr(models, "body", models_body(clef="unloaded", qwen="loaded"))
    rig = Rig(tmp_path, clef, models)
    rig.enqueue("bt-01", "bt-02", "bt-03")
    report = rig.window()
    assert report.scored == 1
    assert "qwen is loaded" in report.stopped
    assert rig.queue.count() == 2


def test_three_failures_in_a_row_stop_the_window_and_keep_the_jobs(tmp_path: Path) -> None:
    rig = Rig(tmp_path, RecordedClef(fail_next=3), FakeModels())
    rig.enqueue("bt-01", "bt-02", "bt-03", "bt-04")
    report = rig.window()
    assert report.failed == 3
    assert "failures in a row" in report.stopped
    assert rig.queue.count() == 4
    assert [j.attempts for j in rig.queue.pending(4)] == [1, 1, 1, 0]


def test_a_job_that_keeps_failing_is_dropped_without_its_text(tmp_path: Path) -> None:
    rig = Rig(tmp_path, RecordedClef(fail_next=MAX_ATTEMPTS), FakeModels())
    rig.enqueue("bt-01")
    for _ in range(MAX_ATTEMPTS):
        rig.window()
    assert rig.queue.count() == 0
    row = rig.log.get(rig.ids["bt-01"])
    assert row is not None
    assert row.route == "error"
    assert row.scores == {}


def test_a_message_dropped_after_max_attempts_is_reported_dropped_not_failed(
    tmp_path: Path,
) -> None:
    rig = Rig(tmp_path, RecordedClef(fail_next=MAX_ATTEMPTS), FakeModels())
    rig.enqueue("bt-01")
    for _ in range(MAX_ATTEMPTS - 1):
        report = rig.window()
        assert (report.failed, report.dropped) == (1, 0)
    report = rig.window()
    assert (report.failed, report.dropped) == (0, 1)
    assert "dropped 1" in report.render()
    assert rig.queue.count() == 0


def test_failures_ending_in_a_drop_still_hit_the_failures_in_a_row_limit(
    tmp_path: Path,
) -> None:
    rig = Rig(tmp_path, RecordedClef(fail_next=3), FakeModels())
    rig.enqueue("bt-01", "bt-02", "bt-03", "bt-04")
    rig.window()  # bt-01..bt-03 fail (attempt 1) and stop the window
    assert rig.queue.count() == 4
    rig.clef.fail_next = 2
    rig.window()  # bt-01, bt-02 fail (attempt 2); bt-03, bt-04 score
    assert rig.queue.count() == 2
    rig.clef.fail_next = 3
    rig.enqueue("sc-01")  # fresh job, queued after the two old ones
    # bt-01 and bt-02 drop on their third attempt; sc-01 fails fresh. Before
    # the fix all three counted as failed; the window must stop at the same
    # point either way.
    report = rig.window()
    assert (report.failed, report.dropped) == (1, 2)
    assert "failures in a row" in report.stopped
    assert [j.attempts for j in rig.queue.pending(4)] == [1]  # only sc-01 remains


def test_max_jobs_per_window(tmp_path: Path) -> None:
    rig = Rig(tmp_path, RecordedClef(), FakeModels(), max_jobs=2)
    rig.enqueue("bt-01", "bt-02", "bt-03")
    assert rig.window().scored == 2
    assert rig.queue.count() == 1


def test_an_unreadable_model_list_fails_closed(tmp_path: Path) -> None:
    rig = Rig(tmp_path, RecordedClef(), FakeModels(body={"nope": 1}))
    rig.enqueue("sc-01")
    report = rig.window()
    assert not report.ran
    assert rig.clef.calls == []


def test_scorer_refuses_a_policy_that_does_not_match_the_questions(tmp_path: Path) -> None:
    from clef.client import load_questions as lq
    from clef.policy import PolicyError

    from .helpers import QUESTIONS_V1

    conn = connect(tmp_path / "m.db")
    with pytest.raises(PolicyError):
        Scorer(
            SqliteQueue(conn, max_size=1),
            ReviewStore(tmp_path / "m.db", conn),
            ScoreLog(conn),
            RecordedClef(),
            FakeModels(),
            lq(QUESTIONS_V1),
            load_policy(POLICY_V2),
        )

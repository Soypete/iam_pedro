"""Chapter 5: the scorer expects Clef to be swapped out mid-window.

Real ClefClient, fake router on loopback (tests/fake_router.py) replaying the real
recorded Clef answers. After a swap the router reports another model ("qwen")
loaded for a few polls; the scorer waits for Clef or nothing to be loaded, then
retries the same message. It never retries while the other model stays loaded.
"""

from __future__ import annotations

import asyncio
from pathlib import Path
from typing import Any

from clef.bot.intake import IncomingMessage
from clef.client import load_questions
from clef.db import connect
from clef.http import ClefClient
from clef.policy import Route, load_policy
from clef.retry import RetryPolicy
from clef.review.store import ReviewStore
from clef.scoring.queue import ScoreLog, SqliteQueue
from clef.scoring.scorer import Scorer, WindowReport

from .fake_router import FakeRouter, fake_router, generic_answers
from .helpers import GUILD_ID, MEMBER_USER_ID, POLICY_V2, QUESTIONS_V2, WATCHED_CHANNEL_ID
from .scoring_helpers import T0, recorded_answers, synthetic

FAST = RetryPolicy(attempts=5, base_delay_s=0.0, max_delay_s=0.0, window_wait_s=0.5, poll_s=0.01)
IDS = ("bt-01", "sc-01", "sh-01")


def replay(body: dict[str, Any]) -> dict[str, Any]:
    """The real recorded answer for the message in the state; generic for the warm-up."""
    message = body["state"].split("\nMessage: ", 1)[-1]
    by_text = {" ".join(m.text.split()): sid for sid, m in synthetic().items()}
    sid = by_text.get(message)
    return recorded_answers()[sid] if sid else generic_answers(body)


def _window(
    tmp_path: Path, url: str, policy: RetryPolicy = FAST, warm_up_s: float = 5.0
) -> tuple[WindowReport, SqliteQueue, ReviewStore]:
    conn = connect(tmp_path / "m.db")
    queue = SqliteQueue(conn, max_size=10, clock=lambda: T0)
    review = ReviewStore(tmp_path / "m.db", conn)
    messages = synthetic()
    for n, sid in enumerate(IDS, start=1):
        m = messages[sid]
        queue.put(
            IncomingMessage(
                n, GUILD_ID, WATCHED_CHANNEL_ID, MEMBER_USER_ID, False, False, m.text, T0, f"u{n}"
            ),
            m.channel_topic,
        )
    client = ClefClient(url, timeout=0.2)
    scorer = Scorer(
        queue,
        review,
        ScoreLog(conn),
        client,
        client,
        load_questions(QUESTIONS_V2),
        load_policy(POLICY_V2),
        retry=policy,
        warm_up_s=warm_up_s,
    )
    return asyncio.run(scorer.run_window()), queue, review


def test_every_message_is_scored_through_a_mid_window_swap(tmp_path: Path) -> None:
    script = ["ok", "ok", "timeout", "not_running", "ok", "ok"]  # warm-up, m1, m2 x3, m3
    with fake_router(script, answer=replay, qwen_polls_after_swap=2) as url:
        report, queue, review = _window(tmp_path, url)
    assert report.ran
    assert (report.scored, report.failed, report.stopped) == (3, 0, "")
    assert queue.count() == 0
    assert [f.route for f in review.unposted()] == [Route.OWNER_PING, Route.REVIEW]
    assert [a for a, _ in FakeRouter.posts] == script
    assert FakeRouter.posts[0][1] == "warm-up check"


def test_a_model_that_stays_loaded_ends_the_window_and_blames_no_message(tmp_path: Path) -> None:
    with fake_router(
        ["ok", "ok", "not_running"], answer=replay, qwen_polls_after_swap=10**6
    ) as url:
        report, queue, _ = _window(tmp_path, url)
    assert report.scored == 1
    assert report.failed == 0
    assert "stayed loaded" in report.stopped
    jobs = queue.pending(10)
    assert [j.message.message_id for j in jobs] == [2, 3]
    assert [j.attempts for j in jobs] == [0, 0]  # not the message's fault
    assert len(FakeRouter.posts) == 3  # never asked again while qwen was loaded


def test_a_warm_up_that_never_answers_scores_nothing(tmp_path: Path) -> None:
    with fake_router(["not_running"] * 500, answer=replay) as url:
        report, queue, _ = _window(tmp_path, url, warm_up_s=0.3)
    assert not report.ran
    assert "did not load" in report.reason
    assert queue.count() == 3
    assert {state for _, state in FakeRouter.posts} == {"warm-up check"}


def test_a_message_swapped_out_every_time_counts_as_one_failed_attempt(tmp_path: Path) -> None:
    policy = RetryPolicy(
        attempts=2, base_delay_s=0.0, max_delay_s=0.0, window_wait_s=0.5, poll_s=0.01
    )
    with fake_router(["ok", "not_running", "not_running"], answer=replay) as url:
        report, queue, _ = _window(tmp_path, url, policy=policy)
    assert report.failed == 1
    assert report.scored == 2
    [job] = queue.pending(10)
    assert job.attempts == 1  # retried next window, dropped after MAX_ATTEMPTS windows

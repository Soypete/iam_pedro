"""clef-score-set when Clef shares the GPU: warm up first, retry the same message on a swap."""

from pathlib import Path

import pytest

from clef.http import ClefClient
from clef.messageset import load_message_set
from clef.retry import RetryPolicy
from clef.scoreset import ScoreSetError, score_set

from .fake_router import FakeRouter, fake_router
from .helpers import MESSAGE_SET, POLICY_V2, QUESTIONS_V2
from .test_scoreset import read_lines

FAST = RetryPolicy(attempts=5, base_delay_s=0.0, max_delay_s=0.0, window_wait_s=0.5, poll_s=0.01)
IDS = [m.id for m in load_message_set(MESSAGE_SET)]


def _run(url: str, out: Path, **kw: object) -> object:
    return score_set(
        MESSAGE_SET,
        QUESTIONS_V2,
        POLICY_V2,
        out,
        client=ClefClient(url, timeout=0.2),
        **kw,  # type: ignore[arg-type]
    )


def test_every_message_is_scored_through_a_mid_run_swap(tmp_path: Path) -> None:
    warm = ["not_running", "ok"]  # the first call finds Clef unloaded
    first, second = ["ok"], ["timeout", "timeout", "not_running", "ok"]  # swapped mid-run
    out = tmp_path / "r.jsonl"
    checks: list[int] = []

    def ready() -> bool:
        checks.append(1)
        return True

    with fake_router(warm + first + second) as url:
        summary = _run(url, out, retry=FAST, ready=ready, warm_up_s=5.0)
    assert summary.scored == len(IDS)  # type: ignore[attr-defined]
    assert summary.errors == 0  # type: ignore[attr-defined]
    rows = {r["id"]: r for r in read_lines(out) if r["kind"] == "result"}
    assert rows[IDS[0]]["attempts"] == 1
    assert rows[IDS[1]]["attempts"] == 4
    assert all("error" not in r for r in rows.values())
    assert len(checks) == 3
    header = read_lines(out)[0]
    assert "warm_up_s" in header
    assert len(FakeRouter.posts) == 2 + len(IDS) + 3


def test_a_message_that_never_gets_through_is_recorded_and_the_run_goes_on(
    tmp_path: Path,
) -> None:
    policy = RetryPolicy(
        attempts=2, base_delay_s=0.0, max_delay_s=0.0, window_wait_s=0.5, poll_s=0.01
    )
    out = tmp_path / "r.jsonl"
    with fake_router(["ok", "not_running", "not_running"]) as url:
        summary = _run(url, out, retry=policy, warm_up_s=5.0)
    assert summary.errors == 1  # type: ignore[attr-defined]
    failed = next(r for r in read_lines(out) if r.get("id") == IDS[0])
    assert failed["attempts"] == 2
    assert "swapped out" in failed["error"]


def test_warm_up_that_never_answers_stops_before_any_message(tmp_path: Path) -> None:
    out = tmp_path / "r.jsonl"
    with (
        fake_router(["not_running"] * 200) as url,
        pytest.raises(ScoreSetError, match="did not answer"),
    ):
        _run(url, out, retry=FAST, warm_up_s=0.3)
    assert not out.exists()
    assert {state for _, state in FakeRouter.posts} == {"warm-up check"}


def test_a_window_that_stays_closed_stops_the_run_without_a_partial_file(tmp_path: Path) -> None:
    out = tmp_path / "r.jsonl"
    with (
        fake_router(["ok", "not_running"]) as url,
        pytest.raises(ScoreSetError, match="stayed loaded"),
    ):
        _run(url, out, retry=FAST, ready=lambda: False, warm_up_s=5.0)
    assert not out.exists()

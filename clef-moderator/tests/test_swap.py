"""Clef shares one GPU with other models: expect it to be swapped out mid-run.

A timeout or HTTP 400 "not running" means the router swapped models. The client
waits (with backoff, and optionally until the server is idle again) and retries
the same request. A real 400, such as a broken question, is never retried.
"""

import urllib.error

import pytest

from clef.client import ResponseError, load_questions
from clef.http import ClefClient, ClefHTTPError
from clef.retry import ClefSwapError, ClefWarmUpError, RetryPolicy, is_swap

from .fake_router import FakeRouter, fake_router
from .helpers import QUESTIONS_V1

FAST = RetryPolicy(attempts=5, base_delay_s=0.0, max_delay_s=0.0, window_wait_s=0.5, poll_s=0.01)
QUESTIONS = load_questions(QUESTIONS_V1)


def _client(url: str) -> ClefClient:
    return ClefClient(url, timeout=0.2)


def test_a_mid_run_swap_is_retried_until_the_message_is_scored() -> None:
    with fake_router(["timeout", "timeout", "not_running", "ok"]) as url:
        checks: list[bool] = []

        def ready() -> bool:
            checks.append(True)
            return True

        response, attempts = _client(url).ask_retrying("hello", QUESTIONS, FAST, ready=ready)
    assert attempts == 4
    assert set(response.answers) == set(QUESTIONS)
    assert [a for a, _ in FakeRouter.posts] == ["timeout", "timeout", "not_running", "ok"]
    assert len(checks) == 3  # the idle window was re-checked before every retry


def test_it_gives_up_after_n_attempts() -> None:
    policy = RetryPolicy(
        attempts=3, base_delay_s=0.0, max_delay_s=0.0, window_wait_s=0.5, poll_s=0.01
    )
    with fake_router(["not_running"] * 5) as url, pytest.raises(ClefSwapError) as err:
        _client(url).ask_retrying("hello", QUESTIONS, policy)
    assert err.value.attempts == 3
    assert not err.value.window_closed
    assert len(FakeRouter.posts) == 3


def test_a_window_that_does_not_reopen_stops_without_retrying() -> None:
    with fake_router(["not_running", "ok"]) as url, pytest.raises(ClefSwapError) as err:
        _client(url).ask_retrying("hello", QUESTIONS, FAST, ready=lambda: False)
    assert err.value.window_closed
    assert len(FakeRouter.posts) == 1  # never forced Clef back in


def test_a_real_400_is_not_a_swap_and_is_not_retried() -> None:
    with fake_router(["bad_request", "ok"]) as url, pytest.raises(ClefHTTPError):
        _client(url).ask_retrying("hello", QUESTIONS, FAST)
    assert len(FakeRouter.posts) == 1


def test_backoff_doubles_and_is_capped() -> None:
    policy = RetryPolicy(base_delay_s=10.0, max_delay_s=40.0)
    assert [policy.delay(n) for n in (1, 2, 3, 4)] == [10.0, 20.0, 40.0, 40.0]


@pytest.mark.parametrize(
    ("err", "swap"),
    [
        (TimeoutError("timed out"), True),
        (urllib.error.URLError(TimeoutError("timed out")), True),
        (ConnectionResetError(), True),
        (ClefHTTPError(400, '{"error":{"message":"model name=clef is not running"}}'), True),
        (ClefHTTPError(503, "Loading model"), True),
        (ClefHTTPError(400, 'questions.topic: "instructions" must be provided'), False),
        (ClefHTTPError(500, "internal error"), False),
        (ResponseError("missing answer"), False),
    ],
)
def test_what_counts_as_a_swap(err: BaseException, swap: bool) -> None:
    assert is_swap(err) is swap


def test_warm_up_waits_until_clef_answers() -> None:
    with fake_router(["not_running", "timeout", "ok"]) as url:
        waited = _client(url).warm_up(deadline_s=5.0, poll_s=0.01)
    assert waited >= 0.0
    assert len(FakeRouter.posts) == 3
    assert {state for _, state in FakeRouter.posts} == {"warm-up check"}


def test_warm_up_gives_up_at_the_deadline() -> None:
    with fake_router(["not_running"] * 100) as url, pytest.raises(ClefWarmUpError, match=r"0\.3"):
        _client(url).warm_up(deadline_s=0.3, poll_s=0.05)


def test_clef_ask_survives_a_swap(
    monkeypatch: pytest.MonkeyPatch, capsys: pytest.CaptureFixture[str]
) -> None:
    import clef.__main__ as cli

    monkeypatch.setattr(cli, "RETRY", FAST)
    with fake_router(["not_running", "ok"]) as url:
        monkeypatch.setenv("CLEF_BASE_URL", url)
        assert cli.main(["hello there"]) == 0
    assert "scam" in capsys.readouterr().out


def test_any_real_answer_ends_the_warm_up_even_an_error() -> None:
    """A 400 for the warm-up question still means Clef is loaded and answering."""
    with fake_router(["not_running", "bad_request"]) as url:
        _client(url).warm_up(deadline_s=5.0, poll_s=0.01)
    assert len(FakeRouter.posts) == 2

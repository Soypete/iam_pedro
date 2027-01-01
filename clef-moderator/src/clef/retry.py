"""Expect Clef to be swapped out: detect it, wait, retry. Standard library only.

Clef often shares one GPU with other models behind a llama.cpp router that keeps
one model loaded at a time. When another client asks for another model, the
router unloads Clef. A request in flight then times out while the other model
loads, or gets HTTP 400 "model name=clef is not running". That is not a bad
request: the same request works once Clef is back. So:

- ``is_swap`` tells a swap (timeout, dropped connection, "not running" or
  "loading") from a real error, which is never retried;
- ``call_with_retry`` waits with exponential backoff and retries the same call,
  up to ``RetryPolicy.attempts`` times. If you pass ``ready``, it first waits
  until ``ready()`` says the server is idle again, and gives up (``window_closed``)
  rather than push the other model out;
- ``warm_up`` sends a small request until Clef answers, because the first call
  loads it (about 86 s on the reference server).

Nothing here ever unloads a model.
"""

from __future__ import annotations

import time
import urllib.error
from collections.abc import Callable
from dataclasses import dataclass

SWAP_STATUSES = frozenset({400, 404, 503})
SWAP_MARKERS = ("not running", "loading", "unloaded", "not loaded")


class ClefSwapError(RuntimeError):
    """Clef kept being swapped out; the request was not answered."""

    def __init__(self, message: str, *, attempts: int, window_closed: bool) -> None:
        super().__init__(message)
        self.attempts = attempts
        self.window_closed = window_closed
        """True when the server stayed busy with another model, so we stopped asking."""


class ClefWarmUpError(RuntimeError):
    """Clef did not answer a warm-up request before the deadline."""


@dataclass(frozen=True)
class RetryPolicy:
    attempts: int = 5
    """Tries per message, the first one included."""
    base_delay_s: float = 10.0
    max_delay_s: float = 120.0
    window_wait_s: float = 600.0
    """How long to wait for the server to be idle again before giving up."""
    poll_s: float = 15.0
    """How often to check whether the server is idle again."""

    def delay(self, failed_attempt: int) -> float:
        """Seconds to wait after failed attempt ``n`` (1-based): doubles, then caps."""
        return min(self.base_delay_s * float(2 ** (failed_attempt - 1)), self.max_delay_s)


def is_swap(err: BaseException) -> bool:
    if isinstance(err, TimeoutError | ConnectionError):
        return True
    if isinstance(err, urllib.error.URLError) and not isinstance(err, urllib.error.HTTPError):
        return isinstance(err.reason, TimeoutError | ConnectionError)
    status = getattr(err, "status", None)
    detail = str(getattr(err, "detail", "")).lower()
    return status in SWAP_STATUSES and any(marker in detail for marker in SWAP_MARKERS)


def wait_until(
    ready: Callable[[], bool],
    *,
    timeout_s: float,
    poll_s: float,
    sleep: Callable[[float], None] = time.sleep,
    clock: Callable[[], float] = time.monotonic,
) -> bool:
    deadline = clock() + timeout_s
    while True:
        if ready():
            return True
        remaining = deadline - clock()
        if remaining <= 0:
            return False
        sleep(min(poll_s, remaining))


def call_with_retry[T](
    call: Callable[[], T],
    policy: RetryPolicy,
    *,
    ready: Callable[[], bool] | None = None,
    sleep: Callable[[float], None] = time.sleep,
    clock: Callable[[], float] = time.monotonic,
) -> tuple[T, int]:
    """Run ``call``; on a swap, back off, wait for ``ready``, retry. Returns (result, attempts)."""
    for attempt in range(1, policy.attempts + 1):
        try:
            return call(), attempt
        except Exception as err:
            if not is_swap(err):
                raise
            if attempt == policy.attempts:
                raise ClefSwapError(
                    f"Clef was swapped out {attempt} times in a row; last: {err}",
                    attempts=attempt,
                    window_closed=False,
                ) from err
            sleep(policy.delay(attempt))
            if ready is not None and not wait_until(
                ready,
                timeout_s=policy.window_wait_s,
                poll_s=policy.poll_s,
                sleep=sleep,
                clock=clock,
            ):
                raise ClefSwapError(
                    f"another model stayed loaded for {policy.window_wait_s:.0f} s; stopped",
                    attempts=attempt,
                    window_closed=True,
                ) from err
    raise AssertionError("unreachable")  # pragma: no cover - attempts >= 1


def warm_up(
    call: Callable[[float], object],
    *,
    deadline_s: float,
    poll_s: float,
    sleep: Callable[[float], None] = time.sleep,
    clock: Callable[[], float] = time.monotonic,
) -> float:
    """Call ``call(timeout)`` until Clef answers. Returns the seconds it took.

    Only a swap (timeout, "not running", "loading") means "not yet"; any other
    reply, even an HTTP error, means the model is loaded and answering.
    """
    start = clock()
    while True:
        remaining = deadline_s - (clock() - start)
        if remaining <= 0:
            raise ClefWarmUpError(f"Clef did not answer within {deadline_s} s")
        try:
            call(remaining)
        except Exception as err:
            if is_swap(err):
                sleep(min(poll_s, max(deadline_s - (clock() - start), 0.0)))
                continue
            # Any other reply (even an HTTP error) came from a loaded model: it is up.
        return clock() - start

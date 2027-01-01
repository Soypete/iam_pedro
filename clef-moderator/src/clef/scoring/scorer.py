"""Drain the queue in one window: check the model list, score, route, record.

Async so it can run inside the bot: the blocking HTTP calls go to a thread with
``asyncio.to_thread``; every database write stays on the event loop's thread.
"""

from __future__ import annotations

import asyncio
import logging
from collections.abc import Callable, Mapping
from dataclasses import dataclass
from datetime import UTC, datetime
from typing import Protocol

from ..bot.intake import IncomingMessage
from ..client import ClefResponse, Question, QuestionError, ResponseError
from ..http import DEFAULT_RETRY, ClefHTTPError
from ..policy import HARASSMENT, Band, Decision, Flag, Policy, Route, decide
from ..retry import ClefSwapError, ClefWarmUpError, RetryPolicy
from ..review.cards import THREAT_SOURCE
from ..review.model import NewFlag
from ..review.store import ReviewStore
from ..safety.phrases import PhraseMatcher
from ..state import format_state
from .queue import Job, ScoreLog, SqliteQueue, scores_of
from .window import ModelsError, check_window, idle_for_clef, parse_models

log = logging.getLogger("clef.scoring")

MAX_ATTEMPTS = 3
"""A job that fails this many windows is dropped (its text deleted)."""
MAX_FAILURES_IN_A_ROW = 3


class Asker(Protocol):
    def ask_retrying(
        self,
        state: str,
        questions: Mapping[str, Question],
        policy: RetryPolicy,
        *,
        ready: Callable[[], bool] | None = None,
    ) -> tuple[ClefResponse, int]: ...

    def warm_up(self, deadline_s: float = ..., poll_s: float = ...) -> float: ...


class ModelLister(Protocol):
    def list_models(self) -> object: ...


@dataclass(frozen=True)
class WindowReport:
    ran: bool
    reason: str
    scored: int = 0
    flagged: int = 0
    failed: int = 0
    dropped: int = 0
    stopped: str = ""
    """Why the window ended early, if it did."""

    def render(self) -> str:
        if not self.ran:
            return f"waited: {self.reason}"
        line = (
            f"window ({self.reason}): scored {self.scored}, flagged {self.flagged}, "
            f"failed {self.failed}, dropped {self.dropped}"
        )
        return line + (f"; stopped: {self.stopped}" if self.stopped else "")


class Scorer:
    def __init__(
        self,
        queue: SqliteQueue,
        review: ReviewStore,
        score_log: ScoreLog,
        clef: Asker,
        models: ModelLister,
        questions: Mapping[str, Question],
        policy: Policy,
        *,
        max_jobs: int = 200,
        threats: PhraseMatcher | None = None,
        clock: Callable[[], datetime] = lambda: datetime.now(UTC),
        retry: RetryPolicy = DEFAULT_RETRY,
        warm_up_s: float = 180.0,
    ) -> None:
        policy.check_against(questions)
        self.queue = queue
        self.review = review
        self.score_log = score_log
        self.clef = clef
        self.models = models
        self.questions = questions
        self.policy = policy
        self.max_jobs = max_jobs
        # A threat phrase list, if wired: a veiled threat Clef did not flag still gets
        # a review card. Never acts, never pings, never reminds (see _threat_flag).
        self.threats = threats
        self._clock = clock
        self.retry = retry
        self.warm_up_s = warm_up_s
        self._idle_for_clef = idle_for_clef(models)

    async def _check(self, declared: bool) -> tuple[bool, str]:
        try:
            body = await asyncio.to_thread(self.models.list_models)
            check = check_window(parse_models(body), declared=declared)
        except (ModelsError, ClefHTTPError, ResponseError, OSError) as err:
            return False, f"model list unavailable: {err}"
        return check.go, check.reason

    async def run_window(self, *, declared: bool = False) -> WindowReport:
        go, reason = await self._check(declared)
        if not go:
            log.info("not scoring: %s", reason)
            return WindowReport(False, reason)
        try:
            # The first call loads Clef (about 86 s); wait for it before the queue.
            await asyncio.to_thread(self.clef.warm_up, self.warm_up_s, self.retry.poll_s)
        except ClefWarmUpError as err:
            log.warning("not scoring: Clef did not load: %s", err)
            return WindowReport(False, f"Clef did not load: {err}")
        scored = flagged = failed = dropped = in_a_row = 0
        stopped = ""
        for n, job in enumerate(self.queue.pending(self.max_jobs)):
            if n > 0:
                # Someone may have loaded another model since; don't swap it out.
                go, why = await self._check(declared)
                if not go:
                    stopped = why
                    break
            outcome = await self._score(job)
            if outcome == "window_closed":
                stopped = (
                    "another model stayed loaded after Clef was swapped out; the rest stays queued"
                )
                break
            if outcome in ("failed", "dropped_after_failures"):
                # A drop after MAX_ATTEMPTS failed windows is still a scoring
                # failure, so it counts toward the failures-in-a-row limit.
                if outcome == "failed":
                    failed += 1
                else:
                    dropped += 1
                in_a_row += 1
                if in_a_row >= MAX_FAILURES_IN_A_ROW:
                    stopped = f"{MAX_FAILURES_IN_A_ROW} failures in a row"
                    break
                continue
            in_a_row = 0
            if outcome == "dropped":
                dropped += 1
            else:
                scored += 1
                flagged += outcome == "flagged"
        report = WindowReport(True, reason, scored, flagged, failed, dropped, stopped)
        log.info(report.render())
        return report

    def _threat_flag(self, m: IncomingMessage, at: datetime) -> None:
        """One review card for a threat-phrase match. Never acts, pings or reminds.

        Only called when Clef gave no flag for the message and it has no flag yet,
        so Clef's own results are never hidden and no message gets two cards.
        """
        assert m.guild_id is not None  # the queue only holds server messages
        self.review.add_flag(
            NewFlag(
                message_id=m.message_id,
                guild_id=m.guild_id,
                channel_id=m.channel_id,
                author_id=m.author_id,
                jump_url=m.jump_url,
                text=m.text,
                posted_at=m.posted_at,
                scored_at=at,
                decision=Decision(
                    Route.REVIEW,
                    # The matcher is binary: 1.0 is not a Clef score, and the card
                    # shows no number for it.
                    (Flag(HARASSMENT, Band.NEEDS_HUMAN, 1.0),),
                    (),
                ),
                source=THREAT_SOURCE,
            )
        )
        log.warning(
            "message %s: threat phrase matched (Clef did not flag it); card only",
            m.message_id,
        )

    def _drop(self, job: Job, route: str) -> None:
        m = job.message
        at = self._clock()
        self.score_log.record(m.message_id, m.channel_id, m.posted_at, at, route, {})
        if (
            route == "error"
            and self.threats is not None
            and self.threats.match(m.text) is not None
            and not self.review.has_flag(m.message_id)
        ):
            # Clef never gave a score, so nothing is weakened: a threat match still
            # gets its card.
            self._threat_flag(m, at)
        self.queue.remove(m.message_id)

    async def _score(self, job: Job) -> str:
        m = job.message
        try:
            state = format_state(m.text, job.channel_topic)
        except QuestionError:
            self._drop(job, "error")
            return "dropped"
        try:
            response, tries = await asyncio.to_thread(
                self.clef.ask_retrying, state, self.questions, self.retry, ready=self._idle_for_clef
            )
        except ClefSwapError as err:
            if err.window_closed:
                # Not the message's fault: it stays queued with its attempts unchanged.
                log.info("message %s: window closed after a swap (%s)", m.message_id, err)
                return "window_closed"
            return self._failed(job, err)
        except (ClefHTTPError, ResponseError, OSError) as err:
            return self._failed(job, err)
        if tries > 1:
            log.info(
                "message %s: scored after %d tries (Clef was swapped out)", m.message_id, tries
            )
        return self._record(job, response)

    def _failed(self, job: Job, err: Exception) -> str:
        """One failed window for this message; dropped after MAX_ATTEMPTS windows."""
        m = job.message
        attempts = self.queue.mark_failed(m.message_id)
        log.warning("message %s: scoring failed (%s), attempt %d", m.message_id, err, attempts)
        if attempts >= MAX_ATTEMPTS:
            self._drop(job, "error")
            return "dropped_after_failures"
        return "failed"

    def _record(self, job: Job, response: ClefResponse) -> str:
        m = job.message
        decision = decide(response, self.policy)
        scored_at = self._clock()
        duplicate_ping = decision.route is Route.OWNER_PING and self.review.has_owner_ping(
            m.message_id
        )
        threat_card = False
        if duplicate_ping:
            log.info("message %s: self-harm card already posted by the phrase check", m.message_id)
        elif decision.route is not Route.LOG_ONLY:
            assert m.guild_id is not None  # the queue only holds server messages
            self.review.add_flag(
                NewFlag(
                    message_id=m.message_id,
                    guild_id=m.guild_id,
                    channel_id=m.channel_id,
                    author_id=m.author_id,
                    jump_url=m.jump_url,
                    text=m.text,
                    posted_at=m.posted_at,
                    scored_at=scored_at,
                    decision=decision,
                )
            )
        elif (
            self.threats is not None
            and self.threats.match(m.text) is not None
            and not self.review.has_flag(m.message_id)
        ):
            # Clef flagged nothing; a veiled threat still gets its card (card only).
            self._threat_flag(m, scored_at)
            threat_card = True
        self.score_log.record(
            m.message_id,
            m.channel_id,
            m.posted_at,
            scored_at,
            decision.route.value,
            scores_of(response),
        )
        self.queue.remove(m.message_id)
        return "flagged" if (threat_card or decision.route is not Route.LOG_ONLY) else "scored"

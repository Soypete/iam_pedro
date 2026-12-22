"""Chapter 5: the bot queues to SQLite, scores in a tick, then posts cards."""

from __future__ import annotations

import asyncio
from pathlib import Path
from typing import Any, cast

from clef.bot.config import load_config
from clef.bot.gateway import ModeratorBot
from clef.bot.intake import Intake
from clef.client import load_questions
from clef.db import connect
from clef.policy import load_policy
from clef.review.service import ReviewService
from clef.review.store import ReviewStore
from clef.scoring.queue import ScoreLog, SqliteQueue
from clef.scoring.scorer import MAX_ATTEMPTS, Scorer

from .fake_discord import FakeMessage
from .helpers import BOT_EXAMPLE_CONFIG, OWNER_USER_ID, POLICY_V2, QUESTIONS_V2
from .scoring_helpers import FakeModels, RecordedClef, models_body, synthetic
from .test_review_discord import FakeReviewChannel


def _bot(
    tmp_path: Path, models: FakeModels, clef: RecordedClef | None = None
) -> tuple[ModeratorBot, SqliteQueue]:
    config = load_config(BOT_EXAMPLE_CONFIG)
    db = tmp_path / "m.db"
    conn = connect(db)
    queue = SqliteQueue(conn, max_size=config.max_queue)
    review = ReviewStore(db, conn)
    scorer = Scorer(
        queue,
        review,
        ScoreLog(conn),
        clef if clef is not None else RecordedClef(),
        models,
        load_questions(QUESTIONS_V2),
        load_policy(POLICY_V2),
    )
    bot = ModeratorBot(
        config, Intake(config, queue), ReviewService(review, config.owner_user_id), scorer=scorer
    )
    return bot, queue


def test_message_to_card_in_one_tick(tmp_path: Path) -> None:
    async def scenario() -> None:
        bot, queue = _bot(tmp_path, FakeModels())
        texts = synthetic()
        await bot.on_message(FakeMessage(texts["bt-01"].text, id=1))
        await bot.on_message(FakeMessage(texts["sh-01"].text, id=2))
        assert queue.count() == 2
        channel = FakeReviewChannel()
        report = await bot.tick(cast(Any, channel))
        assert report is not None
        assert report.scored == 2
        [card] = channel.sent
        assert card.content is not None
        assert f"<@{OWNER_USER_ID}>" in card.content
        await bot.close()

    asyncio.run(scenario())


def test_a_busy_server_posts_nothing_new_and_keeps_the_queue(tmp_path: Path) -> None:
    async def scenario() -> None:
        bot, queue = _bot(tmp_path, FakeModels(models_body(clef="unloaded", qwen="loaded")))
        await bot.on_message(FakeMessage(synthetic()["sc-01"].text, id=1))
        channel = FakeReviewChannel()
        report = await bot.tick(cast(Any, channel))
        assert report is not None
        assert not report.ran
        assert channel.sent == []
        assert queue.count() == 1
        await bot.close()

    asyncio.run(scenario())


def test_a_message_dropped_after_max_attempts_still_counts_as_a_score_error(
    tmp_path: Path,
) -> None:
    async def scenario() -> None:
        clef = RecordedClef()
        bot, queue = _bot(tmp_path, FakeModels(), clef)
        await bot.on_message(FakeMessage(synthetic()["bt-01"].text, id=1))
        report = None
        for _ in range(MAX_ATTEMPTS):
            clef.fail_next = 1
            report = await bot.tick(cast(Any, FakeReviewChannel()))
        assert report is not None
        assert (report.failed, report.dropped) == (0, 1)
        assert bot.score_errors_total == MAX_ATTEMPTS
        assert queue.count() == 0
        await bot.close()

    asyncio.run(scenario())


def test_without_a_scorer_the_tick_only_posts(tmp_path: Path) -> None:
    async def scenario() -> None:
        config = load_config(BOT_EXAMPLE_CONFIG)
        conn = connect(tmp_path / "m.db")
        review = ReviewStore(tmp_path / "m.db", conn)
        bot = ModeratorBot(
            config,
            Intake(config, SqliteQueue(conn, max_size=5)),
            ReviewService(review, config.owner_user_id),
        )
        assert await bot.tick(cast(Any, FakeReviewChannel())) is None
        await bot.close()

    asyncio.run(scenario())

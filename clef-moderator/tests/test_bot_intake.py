"""Chapter 3: which messages the bot queues, and the queue itself."""

import logging

import pytest

from clef.bot.config import load_config
from clef.bot.intake import Enqueued, IncomingMessage, Intake, MemoryQueue, Skip

from .fake_discord import POSTED_AT
from .helpers import (
    BOT_EXAMPLE_CONFIG,
    GUILD_ID,
    MEMBER_USER_ID,
    OTHER_CHANNEL_ID,
    REVIEW_CHANNEL_ID,
    WATCHED_CHANNEL_ID,
)

TOPIC = "local LLMs: running models with llama.cpp, model downloads, GPU setup and prompts"


def _msg(text: str = "anyone know why my goroutine leaks?", **kw: object) -> IncomingMessage:
    fields: dict[str, object] = {
        "message_id": 900000000000000001,
        "guild_id": GUILD_ID,
        "channel_id": WATCHED_CHANNEL_ID,
        "author_id": MEMBER_USER_ID,
        "author_is_bot": False,
        "is_webhook": False,
        "text": text,
        "posted_at": POSTED_AT,
        "jump_url": "https://discord.com/channels/1/2/3",
    }
    fields.update(kw)
    return IncomingMessage(**fields)  # type: ignore[arg-type]


def _intake(max_queue: int = 1000) -> tuple[Intake, MemoryQueue]:
    queue = MemoryQueue(max_size=max_queue)
    return Intake(load_config(BOT_EXAMPLE_CONFIG), queue), queue


def test_a_member_message_in_a_watched_channel_is_queued_with_its_topic() -> None:
    intake, queue = _intake()
    assert intake.handle(_msg()) is None
    [job] = queue.items()
    assert job.message.message_id == 900000000000000001
    assert job.channel_topic == TOPIC


@pytest.mark.parametrize(
    ("message", "reason"),
    [
        (_msg(author_is_bot=True), Skip.BOT_AUTHOR),
        (_msg(is_webhook=True), Skip.WEBHOOK),
        (_msg(guild_id=None), Skip.NOT_IN_GUILD),
        (_msg(guild_id=999999999999999999), Skip.OTHER_GUILD),
        (_msg(channel_id=OTHER_CHANNEL_ID), Skip.NOT_WATCHED),
        (_msg(channel_id=REVIEW_CHANNEL_ID), Skip.NOT_WATCHED),
        (_msg("lol"), Skip.TOO_SHORT),
        (_msg("   \n  "), Skip.TOO_SHORT),
    ],
)
def test_skipped_messages_are_not_queued(message: IncomingMessage, reason: Skip) -> None:
    intake, queue = _intake()
    assert intake.handle(message) is reason
    assert queue.items() == []


def test_length_counts_words_not_padding() -> None:
    intake, _ = _intake()
    assert intake.handle(_msg("  ok  ok  ")) is Skip.TOO_SHORT  # "ok ok" is 5 characters


def test_same_message_twice_is_queued_once() -> None:
    intake, queue = _intake()
    assert intake.handle(_msg()) is None
    assert intake.handle(_msg()) is Skip.DUPLICATE
    assert len(queue.items()) == 1


def test_a_full_queue_drops_and_says_so() -> None:
    queue = MemoryQueue(max_size=1)
    assert queue.put(_msg(message_id=1), TOPIC) is Enqueued.NEW
    assert queue.put(_msg(message_id=1), TOPIC) is Enqueued.DUPLICATE
    assert queue.put(_msg(message_id=2), TOPIC) is Enqueued.FULL
    intake = Intake(load_config(BOT_EXAMPLE_CONFIG), queue)
    assert intake.handle(_msg(message_id=3)) is Skip.QUEUE_FULL


def test_logs_hold_ids_but_never_message_text(caplog: pytest.LogCaptureFixture) -> None:
    private_text = "synthetic text that must not reach a log line"
    intake, _ = _intake()
    with caplog.at_level(logging.DEBUG, logger="clef.bot"):
        intake.handle(_msg(private_text))
        intake.handle(_msg(private_text, channel_id=OTHER_CHANNEL_ID, message_id=2))
    assert "900000000000000001" in caplog.text
    assert private_text not in caplog.text


TESTER_BOT_ID = 700000000000000001


def test_a_listed_tester_bot_is_scored_like_a_member_and_no_other_bot_is() -> None:
    from dataclasses import replace

    config = replace(load_config(BOT_EXAMPLE_CONFIG), test_bot_authors=frozenset({TESTER_BOT_ID}))
    queue = MemoryQueue(max_size=10)
    intake = Intake(config, queue)
    assert intake.handle(_msg(author_id=TESTER_BOT_ID, author_is_bot=True)) is None
    assert intake.handle(_msg(author_id=TESTER_BOT_ID + 1, author_is_bot=True)) is Skip.BOT_AUTHOR
    assert len(queue.items()) == 1


def test_test_bot_authors_is_empty_unless_configured() -> None:
    assert load_config(BOT_EXAMPLE_CONFIG).test_bot_authors == frozenset()

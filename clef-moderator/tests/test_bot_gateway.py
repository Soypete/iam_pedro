"""Chapter 3: the discord.py side, driven by the fake Discord layer (no network)."""

import asyncio
import logging
import sqlite3
from dataclasses import replace
from pathlib import Path
from typing import Any

import discord
import pytest

from clef.bot.config import ScoringConfig, load_config
from clef.bot.gateway import INVITE_PERMISSIONS, ModeratorBot, make_intents, to_incoming
from clef.bot.intake import Intake, MemoryQueue
from clef.review.service import ReviewService
from clef.review.store import ReviewStore

from .fake_discord import POSTED_AT, FakeMessage, FakeUser
from .helpers import BOT_EXAMPLE_CONFIG, GUILD_ID, MEMBER_USER_ID, WATCHED_CHANNEL_ID


def test_intents_are_exactly_guilds_guild_messages_and_message_content() -> None:
    intents = make_intents()
    expected = discord.Intents.none()
    expected.guilds = True
    expected.guild_messages = True
    expected.message_content = True
    assert intents.value == expected.value
    assert not intents.members
    assert not intents.presences
    assert not intents.dm_messages


def test_invite_permissions_can_time_out_but_never_ban_kick_or_delete() -> None:
    p = INVITE_PERMISSIONS
    assert p.view_channel
    assert p.read_message_history
    assert p.send_messages
    assert p.embed_links
    assert p.moderate_members  # deployment: capped timeouts, each authorized by Kei
    for power in (
        "administrator",
        "manage_messages",
        "kick_members",
        "ban_members",
        "manage_channels",
        "manage_guild",
        "manage_roles",
        "mention_everyone",
    ):
        assert not getattr(p, power), power


def test_to_incoming_copies_ids_text_and_time() -> None:
    message = FakeMessage("anyone know why my goroutine leaks?")
    incoming = to_incoming(message)
    assert incoming.message_id == message.id
    assert incoming.guild_id == GUILD_ID
    assert incoming.channel_id == WATCHED_CHANNEL_ID
    assert incoming.author_id == MEMBER_USER_ID
    assert not incoming.author_is_bot
    assert not incoming.is_webhook
    assert incoming.text == message.content
    assert incoming.posted_at == POSTED_AT
    assert incoming.jump_url == message.jump_url


def test_to_incoming_handles_dms_and_webhooks() -> None:
    dm = to_incoming(FakeMessage("hello there from a DM", guild=None))
    assert dm.guild_id is None
    hook = to_incoming(FakeMessage("a webhook post here", webhook_id=7))
    assert hook.is_webhook


def _bot() -> tuple[ModeratorBot, MemoryQueue]:
    config = load_config(BOT_EXAMPLE_CONFIG)
    queue = MemoryQueue(max_size=10)
    review = ReviewService(ReviewStore(Path(":memory:")), config.owner_user_id)
    return ModeratorBot(config, Intake(config, queue), review), queue


def test_on_message_queues_a_watched_message_without_any_network() -> None:
    async def scenario() -> None:
        bot, queue = _bot()
        await bot.on_message(FakeMessage("anyone know why my goroutine leaks?"))
        await bot.on_message(FakeMessage("beep boop I am a bot", id=2, author=FakeUser(bot=True)))
        assert [j.message.message_id for j in queue.items()] == [900000000000000001]
        await bot.close()

    asyncio.run(scenario())


def test_bot_uses_the_narrow_intents_and_mentions_nobody() -> None:
    async def scenario() -> None:
        bot, _ = _bot()
        assert bot.intents.value == make_intents().value
        mentions = bot.allowed_mentions
        assert mentions is not None
        assert not mentions.everyone
        assert not mentions.roles
        assert not mentions.users
        await bot.close()

    asyncio.run(scenario())


def _fast_bot() -> ModeratorBot:
    bot, _ = _bot()
    bot.config = replace(bot.config, scoring=ScoringConfig(1, 200))
    return bot


def test_an_unexpected_error_in_a_round_is_logged_and_the_next_round_still_runs(
    tmp_path: Path, caplog: pytest.LogCaptureFixture
) -> None:
    async def scenario() -> int:
        bot = _fast_bot()
        rounds = 0
        second_round = asyncio.Event()

        async def fake_tick(channel: Any) -> None:
            nonlocal rounds
            rounds += 1
            if rounds == 1:
                raise sqlite3.OperationalError("database is locked")
            second_round.set()

        async def ready() -> None:
            return None

        async def review_channel() -> Any:
            return "review channel"

        stop = False

        bot.tick = fake_tick  # type: ignore[method-assign]
        bot.wait_until_ready = ready  # type: ignore[method-assign]
        bot.review_channel = review_channel  # type: ignore[method-assign]
        bot.is_closed = lambda: stop  # type: ignore[method-assign]
        task = asyncio.create_task(bot._background())
        await asyncio.wait_for(second_round.wait(), timeout=10)
        stop = True
        await task
        await bot.close()
        return rounds

    with caplog.at_level(logging.ERROR, logger="clef.bot.gateway"):
        assert asyncio.run(scenario()) == 2
    assert "database is locked" in caplog.text
    assert "OperationalError" in caplog.text


def test_cancelling_the_background_task_still_stops_it(tmp_path: Path) -> None:
    async def scenario() -> None:
        bot = _fast_bot()
        started = asyncio.Event()

        async def fake_tick(channel: Any) -> None:
            started.set()
            await asyncio.sleep(0.05)

        async def ready() -> None:
            return None

        async def review_channel() -> Any:
            return "review channel"

        bot.tick = fake_tick  # type: ignore[method-assign]
        bot.wait_until_ready = ready  # type: ignore[method-assign]
        bot.review_channel = review_channel  # type: ignore[method-assign]
        bot.is_closed = lambda: False  # type: ignore[method-assign]
        task = asyncio.create_task(bot._background())
        await asyncio.wait_for(started.wait(), timeout=10)
        task.cancel()
        with pytest.raises(asyncio.CancelledError):
            await task
        await bot.close()

    asyncio.run(scenario())

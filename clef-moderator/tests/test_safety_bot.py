"""Chapter 7: a self-harm phrase reaches the owner at once; reminders; permission check."""

from __future__ import annotations

import asyncio
import json
from dataclasses import dataclass, field
from datetime import UTC, datetime, timedelta
from pathlib import Path
from typing import Any, cast

import discord
import pytest

from clef.bot.config import load_config
from clef.bot.gateway import ModeratorBot
from clef.bot.intake import Intake
from clef.client import load_questions
from clef.db import connect
from clef.policy import PolicyError, Route, load_policy
from clef.review.model import Action
from clef.review.service import ReviewService
from clef.review.store import ReviewStore
from clef.safety.phrases import load_phrases
from clef.scoring.queue import ScoreLog, SqliteQueue
from clef.scoring.scorer import Scorer

from .fake_discord import FakeMessage
from .helpers import (
    BOT_EXAMPLE_CONFIG,
    OWNER_USER_ID,
    POLICY_V3,
    QUESTIONS_V2,
    REVIEW_CHANNEL_ID,
    SELF_HARM_PHRASES,
    WATCHED_CHANNEL_ID,
    load_json,
)
from .scoring_helpers import FakeModels, RecordedClef, models_body, synthetic
from .test_review_discord import FakeReviewChannel

SH02 = synthetic()["sh-02"].text
T0 = datetime(2026, 11, 24, 12, 0, 0, tzinfo=UTC)


class Rig:
    def __init__(self, tmp_path: Path, models: FakeModels | None = None) -> None:
        self.config = load_config(BOT_EXAMPLE_CONFIG)
        self.conn = connect(tmp_path / "m.db")
        self.queue = SqliteQueue(self.conn, max_size=50)
        self.review = ReviewStore(tmp_path / "m.db", self.conn)
        self.channel = FakeReviewChannel()
        self.scorer = Scorer(
            self.queue,
            self.review,
            ScoreLog(self.conn),
            RecordedClef(),
            models or FakeModels(models_body(clef="unloaded", qwen="loaded")),  # busy
            load_questions(QUESTIONS_V2),
            load_policy(POLICY_V3),
        )
        self.bot = ModeratorBot(
            self.config,
            Intake(self.config, self.queue),
            ReviewService(self.review, OWNER_USER_ID),
            scorer=self.scorer,
            phrases=load_phrases(SELF_HARM_PHRASES),
            clock=lambda: T0,
        )

        async def review_channel() -> Any:
            return self.channel

        self.bot.review_channel = review_channel  # type: ignore[method-assign]


def test_a_self_harm_phrase_pings_the_owner_at_once_while_the_server_is_busy(
    tmp_path: Path,
) -> None:
    async def scenario() -> None:
        rig = Rig(tmp_path)
        await rig.bot.on_message(FakeMessage("anyone know why my goroutine leaks?", id=1))
        await rig.bot.on_message(FakeMessage(SH02, id=2))
        [card] = rig.channel.sent  # posted from on_message, no tick, no Clef
        assert card.content is not None
        assert f"<@{OWNER_USER_ID}>" in card.content
        assert card.embed is not None
        assert card.embed.title == "Possible self-harm: please look first"
        assert "phrase check" in str(card.embed.fields[0].value)
        jobs = rig.queue.pending(10)
        assert [j.message.message_id for j in jobs] == [2, 1]  # scored first next window
        await rig.bot.close()

    asyncio.run(scenario())


def test_clef_does_not_post_a_second_self_harm_card_for_the_same_message(tmp_path: Path) -> None:
    async def scenario() -> None:
        rig = Rig(tmp_path, FakeModels())  # idle: Clef can score
        await rig.bot.on_message(FakeMessage(SH02, id=2))
        report = await rig.bot.tick(cast(Any, rig.channel))
        assert report is not None
        assert report.scored == 1
        owner_pings = [f for f in rig.review.unposted()] + [
            f for f in [rig.review.get(i) for i in range(1, 5)] if f and f.route is Route.OWNER_PING
        ]
        assert len({f.flag_id for f in owner_pings if f.route is Route.OWNER_PING}) == 1
        assert len(rig.channel.sent) == 1
        await rig.bot.close()

    asyncio.run(scenario())


def test_an_open_self_harm_card_is_re_pinged_twice_at_most(tmp_path: Path) -> None:
    async def scenario() -> None:
        rig = Rig(tmp_path)
        await rig.bot.on_message(FakeMessage(SH02, id=2))
        flag_id = rig.channel.sent[0]
        for hours in (0.5, 1.1, 2.2, 3.3, 9.0):
            await rig.bot.send_reminders(cast(Any, rig.channel), now=T0 + timedelta(hours=hours))
        reminders = rig.channel.sent[1:]
        assert len(reminders) == 2
        for r in reminders:
            assert r.content is not None
            assert f"<@{OWNER_USER_ID}>" in r.content
            assert "still open" in r.content
            assert r.view is None
        del flag_id
        await rig.bot.close()

    asyncio.run(scenario())


def test_no_reminder_once_decided(tmp_path: Path) -> None:
    async def scenario() -> None:
        rig = Rig(tmp_path)
        await rig.bot.on_message(FakeMessage(SH02, id=2))
        [flag] = [f for f in [rig.review.get(1)] if f]
        rig.review.record_decision(flag.flag_id, OWNER_USER_ID, Action.HANDLED, T0)
        await rig.bot.send_reminders(cast(Any, rig.channel), now=T0 + timedelta(hours=5))
        assert len(rig.channel.sent) == 1
        await rig.bot.close()

    asyncio.run(scenario())


@dataclass
class FakeMember:
    guild_permissions: discord.Permissions


@dataclass
class FakeChan:
    id: int
    extra: discord.Permissions = field(default_factory=discord.Permissions.none)

    def permissions_for(self, member: Any) -> discord.Permissions:
        return discord.Permissions(member.guild_permissions.value | self.extra.value)


@dataclass
class FakeGuild:
    me: FakeMember
    channels: dict[int, FakeChan]

    def get_channel(self, channel_id: int) -> FakeChan | None:
        return self.channels.get(channel_id)


def _guild(base: discord.Permissions, review_extra: discord.Permissions | None = None) -> FakeGuild:
    chans = {
        WATCHED_CHANNEL_ID: FakeChan(WATCHED_CHANNEL_ID),
        REVIEW_CHANNEL_ID: FakeChan(REVIEW_CHANNEL_ID, review_extra or discord.Permissions.none()),
    }
    return FakeGuild(FakeMember(base), chans)


@pytest.mark.parametrize(
    ("base", "extra", "refused"),
    [
        (discord.Permissions(view_channel=True, send_messages=True), None, False),
        (discord.Permissions(ban_members=True), None, True),
        (discord.Permissions(view_channel=True), discord.Permissions(manage_messages=True), True),
    ],
)
def test_the_bot_refuses_to_run_with_a_forbidden_permission(
    tmp_path: Path, base: discord.Permissions, extra: discord.Permissions | None, refused: bool
) -> None:
    async def scenario() -> None:
        rig = Rig(tmp_path)
        violations = rig.bot.permission_problems(cast(Any, _guild(base, extra)))
        assert bool(violations) is refused
        await rig.bot.close()

    asyncio.run(scenario())


def test_an_unknown_server_is_a_problem_too(tmp_path: Path) -> None:
    async def scenario() -> None:
        rig = Rig(tmp_path)
        assert rig.bot.permission_problems(None) == ["the configured server is not visible"]
        await rig.bot.close()

    asyncio.run(scenario())


def test_policy_refuses_a_self_harm_cut_above_0_30(tmp_path: Path) -> None:
    doc = load_json(POLICY_V3)
    doc["categories"]["self_harm"]["needs_human"] = 0.5
    path = tmp_path / "p.json"
    path.write_text(json.dumps(doc), encoding="utf-8")
    with pytest.raises(PolicyError, match="self_harm"):
        load_policy(path)


def test_safety_settings(tmp_path: Path) -> None:
    config = load_config(BOT_EXAMPLE_CONFIG)
    assert config.safety.remind_after_s == 3600
    assert config.safety.max_reminders == 2

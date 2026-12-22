"""Chapter 4: buttons that survive a restart, driven by fake interactions (no network)."""

from __future__ import annotations

import asyncio
import re
from dataclasses import dataclass, field
from pathlib import Path
from typing import Any, cast

import discord

from clef.bot.config import BotConfig, load_config
from clef.bot.gateway import ModeratorBot
from clef.bot.intake import Intake, MemoryQueue
from clef.bot.review_ui import FlagButton, UndoButton, mentions_for, to_embed, to_view
from clef.review.cards import build_card
from clef.review.model import Action, Outcome
from clef.review.service import ReviewService
from clef.review.store import ReviewStore

from .helpers import BOT_EXAMPLE_CONFIG, MEMBER_USER_ID, OWNER_USER_ID, REVIEW_CHANNEL_ID
from .review_helpers import NOW, flag_for


@dataclass
class FakeResponse:
    calls: list[tuple[str, dict[str, Any]]] = field(default_factory=list)

    async def edit_message(self, **kwargs: Any) -> None:
        self.calls.append(("edit_message", kwargs))

    async def send_message(self, content: str, **kwargs: Any) -> None:
        self.calls.append(("send_message", {"content": content, **kwargs}))


@dataclass
class FakeActor:
    id: int


@dataclass
class FakeInteraction:
    client: ModeratorBot
    user: FakeActor
    response: FakeResponse = field(default_factory=FakeResponse)


@dataclass
class SentCard:
    content: str | None
    embed: discord.Embed | None
    view: discord.ui.View | None
    allowed_mentions: discord.AllowedMentions


@dataclass
class FakeReviewChannel:
    sent: list[SentCard] = field(default_factory=list)
    next_id: int = 800000000000000001
    id: int = REVIEW_CHANNEL_ID

    async def send(self, content: str | None = None, **kwargs: Any) -> discord.Object:
        self.sent.append(
            SentCard(content, kwargs.get("embed"), kwargs.get("view"), kwargs["allowed_mentions"])
        )
        self.next_id += 1
        return discord.Object(self.next_id - 1)


def _config() -> BotConfig:
    return load_config(BOT_EXAMPLE_CONFIG)


def _bot(db: Path) -> ModeratorBot:
    config = _config()
    store = ReviewStore(db)
    return ModeratorBot(
        config,
        Intake(config, MemoryQueue(10)),
        ReviewService(store, config.owner_user_id, clock=lambda: NOW),
    )


async def _press(bot: ModeratorBot, custom_id: str, actor: int) -> FakeInteraction:
    """What discord.py does when a click arrives: match the template, build, call back."""
    match = re.fullmatch(FlagButton.__discord_ui_compiled_template__, custom_id)
    assert match is not None, custom_id
    interaction = FakeInteraction(bot, FakeActor(actor))
    base = discord.ui.Button[discord.ui.View](custom_id=custom_id)
    item = await FlagButton.from_custom_id(cast(Any, interaction), base, match)
    await item.callback(cast(Any, interaction))
    return interaction


def test_setup_hook_registers_the_persistent_button(tmp_path: Path) -> None:
    async def scenario() -> None:
        bot = _bot(tmp_path / "m.db")
        registered: list[object] = []
        bot.add_dynamic_items = lambda *items: registered.extend(items)  # type: ignore[method-assign]
        await bot.setup_hook()
        assert registered == [FlagButton, UndoButton]
        await bot.close()

    asyncio.run(scenario())


def test_post_pending_sends_self_harm_first_and_pings_only_the_owner(tmp_path: Path) -> None:
    async def scenario() -> None:
        bot = _bot(tmp_path / "m.db")
        store = bot.review.store
        store.add_flag(flag_for("sc-01", message_id=1))
        store.add_flag(flag_for("sh-01", message_id=2))
        channel = FakeReviewChannel()
        posted = await bot.post_pending(cast(Any, channel))
        assert posted == 2
        harm, scam = channel.sent
        assert harm.content is not None
        assert f"<@{OWNER_USER_ID}>" in harm.content
        assert harm.allowed_mentions.users == [discord.Object(OWNER_USER_ID)]
        assert not harm.allowed_mentions.everyone
        assert not harm.allowed_mentions.roles
        assert scam.content is None
        assert not scam.allowed_mentions.users
        assert harm.view is not None
        assert harm.view.timeout is None  # persistent
        assert store.unposted() == []
        assert await bot.post_pending(cast(Any, channel)) == 0  # idempotent
        await bot.close()

    asyncio.run(scenario())


def test_a_click_survives_a_restart_and_lands_in_sqlite(tmp_path: Path) -> None:
    db = tmp_path / "moderator.db"

    async def before_restart() -> str:
        bot = _bot(db)
        flag_id = bot.review.store.add_flag(flag_for("sc-01"))
        channel = FakeReviewChannel()
        await bot.post_pending(cast(Any, channel))
        view = channel.sent[0].view
        assert view is not None
        ids = [cast(Any, child).custom_id for child in view.children]
        await bot.close()
        bot.review.store.close()
        assert ids[0] == f"mod:approve:{flag_id}"
        return str(ids[0])

    async def after_restart(custom_id: str) -> None:
        bot = _bot(db)  # a new process: new client, store reopened from the file
        interaction = await _press(bot, custom_id, OWNER_USER_ID)
        [(kind, kwargs)] = interaction.response.calls
        assert kind == "edit_message"
        view = kwargs["view"]
        assert view is not None
        assert view.timeout is None  # persistent
        assert list(view.children) == []  # decided, no action: no buttons left
        assert kwargs["embed"].title.startswith("Approved")
        flag_id = int(custom_id.rsplit(":", 1)[1])
        flag = bot.review.store.get(flag_id)
        assert flag is not None
        assert flag.decision is Action.APPROVE
        assert flag.decided_by == OWNER_USER_ID
        await bot.close()

    custom_id = asyncio.run(before_restart())
    asyncio.run(after_restart(custom_id))


def test_someone_else_gets_a_private_refusal(tmp_path: Path) -> None:
    async def scenario() -> None:
        bot = _bot(tmp_path / "m.db")
        flag_id = bot.review.store.add_flag(flag_for("sc-01"))
        interaction = await _press(bot, f"mod:approve:{flag_id}", MEMBER_USER_ID)
        [(kind, kwargs)] = interaction.response.calls
        assert kind == "send_message"
        assert kwargs["ephemeral"] is True
        [attempt] = bot.review.store.attempts(flag_id)
        assert attempt.outcome is Outcome.NOT_OWNER
        await bot.close()

    asyncio.run(scenario())


def test_template_refuses_other_custom_ids() -> None:
    template = FlagButton.__discord_ui_compiled_template__
    for bad in ("mod:ban:1", "mod:approve:", "mod:approve:0", "mod:approve:1x", "x:approve:1"):
        assert re.fullmatch(template, bad) is None, bad


def test_embed_view_and_mentions_from_a_card(tmp_path: Path) -> None:
    async def scenario() -> None:
        store = ReviewStore(tmp_path / "m.db")
        flag = store.get(store.add_flag(flag_for("sh-01")))
        assert flag is not None
        card = build_card(flag, OWNER_USER_ID)
        embed = to_embed(card)
        assert embed.title == card.title
        assert embed.colour is not None
        assert embed.colour.value == card.colour
        view = to_view(card)
        assert view.timeout is None
        assert [cast(Any, c).item.label for c in view.children] == ["Handled", "Not self-harm"]
        mentions = mentions_for(card)
        assert mentions.users == [discord.Object(OWNER_USER_ID)]

    asyncio.run(scenario())

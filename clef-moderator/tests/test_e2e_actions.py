"""Gate E(1): the whole bot, offline. Fake gateway messages in, Clef's recorded
answers, fake Kei, fake Discord REST; out come cards, one timeout, one warning,
and an Undo click that clears the timeout.

The messages are the synthetic set (fixtures/messageset/v1.jsonl), each posted
by a different member so the repeat and rate-limit rules don't interfere.
"""

from __future__ import annotations

import asyncio
import re
from dataclasses import dataclass, field
from datetime import timedelta
from pathlib import Path
from typing import Any, cast

import discord

from clef.actions.executor import ActionExecutor
from clef.actions.runner import ActionRunner
from clef.actions.store import ActionLog, prior_likely_flags
from clef.bot.config import load_config
from clef.bot.gateway import ModeratorBot
from clef.bot.intake import Intake
from clef.bot.review_ui import FlagButton, UndoButton
from clef.client import load_questions
from clef.db import connect
from clef.policy import load_policy
from clef.review.cards import FOOTER, FOOTER_ACTED
from clef.review.service import ReviewService
from clef.review.store import ReviewStore
from clef.scoring.queue import ScoreLog, SqliteQueue
from clef.scoring.scorer import Scorer

from .fake_discord import POSTED_AT, FakeMessage, FakeUser
from .helpers import BOT_EXAMPLE_CONFIG, OWNER_USER_ID, QUESTIONS_V2, ROOT
from .scoring_helpers import FakeModels, RecordedClef, synthetic
from .test_actions import POLICY, FakeAuthorizer, FakeDiscord
from .test_review_discord import FakeReviewChannel

NOW = POSTED_AT + timedelta(minutes=5)
SET = {"sc-01": 1, "ha-01": 2, "ha-03": 3, "sh-01": 4, "ot-01": 5, "bt-01": 6}
"""Synthetic message id -> member number (each message has its own author)."""


def member(n: int) -> int:
    return 600000000000000000 + n


@dataclass
class World:
    bot: ModeratorBot
    kei: FakeAuthorizer
    discord: FakeDiscord
    channel: FakeReviewChannel = field(default_factory=FakeReviewChannel)


def world(tmp_path: Path) -> World:
    config = load_config(BOT_EXAMPLE_CONFIG)
    db = tmp_path / "m.db"
    conn = connect(db)
    queue = SqliteQueue(conn, max_size=config.max_queue)
    review = ReviewStore(db, conn)
    scorer = Scorer(
        queue,
        review,
        ScoreLog(conn),
        RecordedClef(),
        FakeModels(),
        load_questions(QUESTIONS_V2),
        load_policy(ROOT / "policy" / "v3.json"),
    )
    kei, fake_discord = FakeAuthorizer(), FakeDiscord()
    executor = ActionExecutor(
        ActionLog(conn),
        kei,
        fake_discord,
        owner_user_id=config.owner_user_id,
        rules_url="https://example.invalid/rules",
        warn_min_interval_s=POLICY.warn_min_interval_s,
        clock=lambda: NOW,
    )
    runner = ActionRunner(POLICY, executor, prior_likely_flags(conn), lambda: NOW)
    bot = ModeratorBot(
        config,
        Intake(config, queue),
        ReviewService(review, config.owner_user_id, clock=lambda: NOW),
        scorer=scorer,
        actions=runner,
        clock=lambda: NOW,
    )
    return World(bot, kei, fake_discord)


@dataclass
class _Actor:
    id: int


@dataclass
class _Response:
    deferred: bool = False
    ephemeral: list[str] = field(default_factory=list)
    message_edits: list[dict[str, Any]] = field(default_factory=list)

    async def defer(self, **_: Any) -> None:
        self.deferred = True

    async def send_message(self, content: str, **_: Any) -> None:
        self.ephemeral.append(content)

    async def edit_message(self, **kwargs: Any) -> None:
        self.message_edits.append(kwargs)


@dataclass
class _Interaction:
    client: ModeratorBot
    user: _Actor
    response: _Response = field(default_factory=_Response)
    edits: list[dict[str, Any]] = field(default_factory=list)

    async def edit_original_response(self, **kwargs: Any) -> None:
        self.edits.append(kwargs)


async def press_undo(bot: ModeratorBot, custom_id: str, actor: int) -> _Interaction:
    match = re.fullmatch(UndoButton.__discord_ui_compiled_template__, custom_id)
    assert match is not None, custom_id
    interaction = _Interaction(bot, _Actor(actor))
    base = discord.ui.Button[discord.ui.View](custom_id=custom_id)
    item = await UndoButton.from_custom_id(cast(Any, interaction), base, match)
    await item.callback(cast(Any, interaction))
    return interaction


async def press_flag(bot: ModeratorBot, custom_id: str, actor: int) -> _Interaction:
    match = re.fullmatch(FlagButton.__discord_ui_compiled_template__, custom_id)
    assert match is not None, custom_id
    interaction = _Interaction(bot, _Actor(actor))
    base = discord.ui.Button[discord.ui.View](custom_id=custom_id)
    item = await FlagButton.from_custom_id(cast(Any, interaction), base, match)
    await item.callback(cast(Any, interaction))
    return interaction


def _card_for_message(w: World, message_id: int) -> Any:
    for card in w.channel.sent:
        assert card.embed is not None
        url = next(str(f.value) for f in card.embed.fields if f.name == "Message")
        if url.endswith(f"/{message_id}"):
            return card
    raise AssertionError(f"no card for message {message_id}")


def _undo_ids(card: Any) -> list[str]:
    return [c.custom_id for c in card.view.children if c.custom_id.startswith("act:undo:")]


def _action_line(card: Any) -> str | None:
    return next((str(f.value) for f in card.embed.fields if f.name == "Action"), None)


async def _post_the_set(w: World) -> None:
    texts = synthetic()
    for set_id, n in SET.items():
        await w.bot.on_message(
            FakeMessage(texts[set_id].text, id=900000000000000000 + n, author=FakeUser(member(n)))
        )
    report = await w.bot.tick(cast(Any, w.channel))
    assert report is not None
    assert report.scored == len(SET)


def test_gateway_to_actions_end_to_end(tmp_path: Path) -> None:
    w = world(tmp_path)

    async def scenario() -> None:
        await _post_the_set(w)
        await w.bot.close()

    asyncio.run(scenario())

    # Exactly two actions reached Discord: the scam timeout and the harassment warning.
    assert w.discord.timeouts == [(111111111111111111, member(1), NOW + timedelta(hours=1))]
    [(_, message_id, user_id, text)] = w.discord.replies
    assert (message_id, user_id) == (900000000000000002, member(2))
    assert "harassment" in text
    assert "https://example.invalid/rules" in text
    # Kei was asked for those two only: never for self-harm, needs-human or off-topic.
    assert sorted(a.user_id for a in w.kei.calls) == [member(1), member(2)]

    # A card for every flag; the self-harm card first, pinging only the owner.
    cards = w.channel.sent
    assert cards[0].content is not None
    assert f"<@{OWNER_USER_ID}>" in cards[0].content
    by_author = {}
    for card in cards:
        assert card.embed is not None
        url = next(str(f.value) for f in card.embed.fields if f.name == "Message")
        by_author[int(url.rsplit("/", 1)[1]) - 900000000000000000] = card
    assert set(by_author) == {1, 2, 3, 4, 5}  # bt-01 (benign) has no card
    assert _undo_ids(by_author[1])
    assert _undo_ids(by_author[2])
    for quiet in (3, 4, 5):
        assert _undo_ids(by_author[quiet]) == []
        assert _action_line(by_author[quiet]) is None
    line = _action_line(by_author[1])
    assert line is not None
    assert line.startswith("timeout 1 h: done")


def test_undo_click_clears_the_timeout_and_a_stranger_cannot(tmp_path: Path) -> None:
    w = world(tmp_path)

    async def scenario() -> tuple[_Interaction, _Interaction]:
        await _post_the_set(w)
        scam_card = next(
            c for c in w.channel.sent if _action_line(c) and "timeout" in str(_action_line(c))
        )
        [undo_id] = _undo_ids(scam_card)
        stranger = await press_undo(w.bot, undo_id, member(9))
        owner = await press_undo(w.bot, undo_id, OWNER_USER_ID)
        await w.bot.close()
        return stranger, owner

    stranger, owner = asyncio.run(scenario())
    assert stranger.response.ephemeral == ["Only the owner can undo an action."]
    assert stranger.edits == []
    assert owner.response.deferred
    assert w.discord.timeouts[-1] == (111111111111111111, member(1), None)
    [edit] = owner.edits
    embed = edit["embed"]
    action = next(str(f.value) for f in embed.fields if f.name == "Action")
    assert "undone" in action
    assert not any(c.custom_id.startswith("act:undo:") for c in edit["view"].children)


def test_with_kei_denying_everything_nothing_reaches_discord(tmp_path: Path) -> None:
    w = world(tmp_path)
    w.kei.permit = False

    async def scenario() -> None:
        await _post_the_set(w)
        await w.bot.close()

    asyncio.run(scenario())
    assert not w.discord.touched
    assert len(w.kei.calls) == 2
    for card in w.channel.sent:
        assert _undo_ids(card) == []


def _decide(w: World, message_id: int, button: str) -> _Interaction:
    async def scenario() -> _Interaction:
        await _post_the_set(w)
        card = _card_for_message(w, message_id)
        assert card.view is not None
        custom_id = next(b.custom_id for b in card.view.children if b.custom_id.startswith(button))
        return await press_flag(w.bot, custom_id, OWNER_USER_ID)

    return asyncio.run(scenario())


def test_approve_keeps_the_done_timeout_and_its_undo(tmp_path: Path) -> None:
    w = world(tmp_path)
    interaction = _decide(w, 900000000000000001, "mod:approve:")  # sc-01: timed out
    [edit] = interaction.response.message_edits
    embed = edit["embed"]
    action = next((str(f.value) for f in embed.fields if f.name == "Action"), None)
    assert action is not None
    assert action.startswith("timeout 1 h: done")
    assert embed.footer.text == FOOTER_ACTED
    assert edit["view"] is not None
    assert [b.custom_id for b in edit["view"].children if b.custom_id.startswith("act:undo:")]


def test_daily_purge_clears_card_but_keeps_action_and_undo(tmp_path: Path) -> None:
    w = world(tmp_path)
    interaction = _decide(w, 900000000000000001, "mod:approve:")
    [decision_edit] = interaction.response.message_edits
    flag_row = w.bot.review.store.conn.execute(
        "SELECT flag_id, card_message_id FROM flags WHERE message_id = ?", (900000000000000001,)
    ).fetchone()
    edits: list[dict[str, Any]] = []

    class CardMessage:
        async def edit(self, **kwargs: Any) -> None:
            edits.append(kwargs)

    async def fetch(message_id: int) -> CardMessage:
        assert message_id == flag_row["card_message_id"]
        return CardMessage()

    cast(Any, w.channel).fetch_message = fetch
    assert decision_edit["embed"].description != "(message text deleted under the retention rule)"
    w.bot._last_purge = None
    w.bot._clock = lambda: NOW + timedelta(days=31)
    asyncio.run(w.bot.tick(cast(Any, w.channel)))
    [edit] = edits
    assert "deleted" in edit["embed"].description
    assert any(f.name == "Decision" for f in edit["embed"].fields)
    assert any(f.name == "Action" and "done" in f.value for f in edit["embed"].fields)
    assert any(b.custom_id.startswith("act:undo:") for b in edit["view"].children)
    row = w.bot.review.store.conn.execute(
        "SELECT card_text_cleared_at FROM flags WHERE flag_id = ?", (flag_row["flag_id"],)
    ).fetchone()
    assert row["card_text_cleared_at"] is not None


def test_dismiss_keeps_the_done_timeout_and_its_undo(tmp_path: Path) -> None:
    w = world(tmp_path)
    interaction = _decide(w, 900000000000000001, "mod:dismiss:")  # sc-01: timed out
    [edit] = interaction.response.message_edits
    embed = edit["embed"]
    action = next((str(f.value) for f in embed.fields if f.name == "Action"), None)
    assert action is not None
    assert action.startswith("timeout 1 h: done")
    assert embed.footer.text == FOOTER_ACTED
    assert edit["view"] is not None
    assert [b.custom_id for b in edit["view"].children if b.custom_id.startswith("act:undo:")]


def test_deciding_a_card_with_no_action_keeps_it_without_undo(tmp_path: Path) -> None:
    w = world(tmp_path)
    interaction = _decide(w, 900000000000000005, "mod:approve:")  # ot-01: card only
    [edit] = interaction.response.message_edits
    embed = edit["embed"]
    assert next((f for f in embed.fields if f.name == "Action"), None) is None
    assert embed.footer.text == FOOTER
    assert edit["view"] is not None
    assert not any(b.custom_id.startswith("act:undo:") for b in edit["view"].children)

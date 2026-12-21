"""Deployment: the bot with actions on, health and metrics, and the new config fields."""

from __future__ import annotations

import asyncio
import json
from collections.abc import Coroutine
from datetime import timedelta
from pathlib import Path
from typing import Any

import discord
import pytest
from aiohttp.test_utils import TestClient, TestServer

from clef.bot.config import ConfigError, load_config
from clef.bot.gateway import ModeratorBot
from clef.bot.intake import Intake, MemoryQueue
from clef.ops.health import STALE_ROUNDS, BotState, build_app, render_metrics
from clef.policy import Route
from clef.review.cards import FOOTER_ACTED, UNDO_TEMPLATE
from clef.review.service import ReviewService

from .helpers import BOT_EXAMPLE_CONFIG
from .test_actions import MEMBER, NOW, OWNER, Rig, _flag, likely, needs_human, rig
from .test_review_discord import FakeReviewChannel


def run[T](coro: Coroutine[Any, Any, T]) -> T:
    return asyncio.run(coro)


def _bot(r: Rig) -> ModeratorBot:
    config = load_config(BOT_EXAMPLE_CONFIG)
    return ModeratorBot(
        config,
        Intake(config, MemoryQueue(10)),
        ReviewService(r.store, config.owner_user_id, clock=lambda: NOW),
        actions=r.runner,
        clock=lambda: NOW,
    )


def _ids(card: Any) -> list[str]:
    return [item.custom_id for item in card.view.children]


def test_cards_show_the_action_and_only_acted_cards_get_undo(tmp_path: Path) -> None:
    r = rig(tmp_path)
    _flag(r.store, needs_human("self_harm", 0.4), route=Route.OWNER_PING, message_id=9 * 10**17 + 1)
    _flag(r.store, needs_human("harassment"), message_id=9 * 10**17 + 2)
    _flag(r.store, likely("scam"), message_id=9 * 10**17 + 3)
    bot = _bot(r)
    channel = FakeReviewChannel()

    async def scenario() -> None:
        await bot.post_pending(channel)  # type: ignore[arg-type]
        await bot.close()

    run(scenario())
    self_harm, human, scam = channel.sent
    assert r.discord.timeouts == [(r.store.get(3).guild_id, MEMBER, NOW + timedelta(hours=1))]  # type: ignore[union-attr]
    assert not any(i.startswith("act:undo") for i in _ids(self_harm))
    assert not any(i.startswith("act:undo") for i in _ids(human))
    assert any(i.startswith("act:undo") for i in _ids(scam))
    assert scam.embed is not None
    action_field = [f.value for f in scam.embed.fields if f.name == "Action"]
    assert action_field
    assert str(action_field[0]).startswith("timeout 1 h: done")
    assert scam.embed.footer.text == FOOTER_ACTED


def test_undo_from_the_bot_clears_the_timeout_and_rebuilds_the_card(tmp_path: Path) -> None:
    r = rig(tmp_path)
    flag = _flag(r.store, likely("scam"))
    bot = _bot(r)

    async def scenario() -> tuple[bool, str, Any]:
        await bot.post_pending(FakeReviewChannel())  # type: ignore[arg-type]
        action = r.executor.log.for_flag(flag.flag_id)
        assert action is not None
        result = await bot.undo_action(action.action_id, OWNER)
        await bot.close()
        return result

    done, _, card = run(scenario())
    assert done
    assert r.discord.timeouts[-1][2] is None
    assert card is not None
    assert not any("act:undo" in b.custom_id for b in card.buttons)


def test_undo_template_matches_the_custom_id() -> None:
    import re

    assert re.fullmatch(UNDO_TEMPLATE, "act:undo:42")
    assert not re.fullmatch(UNDO_TEMPLATE, "act:ban:42")


class _Me:
    def __init__(self, perms: discord.Permissions) -> None:
        self.guild_permissions = perms


class _Channel:
    def __init__(self, perms: discord.Permissions) -> None:
        self._perms = perms

    def permissions_for(self, _: Any) -> discord.Permissions:
        return self._perms


class _Guild:
    def __init__(self, perms: discord.Permissions) -> None:
        self.me = _Me(perms)
        self._perms = perms

    def get_channel(self, _: int) -> _Channel:
        return _Channel(self._perms)


def test_with_actions_on_the_bot_requires_moderate_members(tmp_path: Path) -> None:
    bot = _bot(rig(tmp_path))
    base = discord.Permissions(view_channel=True, read_message_history=True, send_messages=True)
    problems = bot.permission_problems(_Guild(base))
    assert "missing moderate_members (server-wide; needed for actions)" in problems
    ok = discord.Permissions(base.value | discord.Permissions(moderate_members=True).value)
    assert bot.permission_problems(_Guild(ok)) == []
    run(bot.close())


@pytest.mark.parametrize(
    "power", ["ban_members", "kick_members", "manage_messages", "administrator"]
)
def test_with_actions_on_forbidden_powers_still_stop_the_bot(tmp_path: Path, power: str) -> None:
    bot = _bot(rig(tmp_path))
    perms = discord.Permissions(
        view_channel=True,
        read_message_history=True,
        send_messages=True,
        moderate_members=True,
        **{power: True},
    )
    assert any(power in p for p in bot.permission_problems(_Guild(perms)))
    run(bot.close())


# --- /healthz and /metrics ------------------------------------------------------------


def test_metrics_are_ids_and_counts_only(tmp_path: Path) -> None:
    r = rig(tmp_path)
    _flag(r.store, needs_human("self_harm", 0.4), route=Route.OWNER_PING, message_id=9 * 10**17 + 1)
    flag = _flag(r.store, likely("scam"), message_id=9 * 10**17 + 2)
    run(r.runner.for_flag(flag))
    text = render_metrics(BotState(True, NOW, 3, NOW, True), r.store.conn)
    assert "clef_gateway_connected 1" in text
    assert "clef_queue_depth 0" in text
    assert "clef_score_errors_total 3" in text
    assert "clef_self_harm_open 1" in text
    assert f"clef_last_score_window_timestamp {NOW.timestamp():.0f}" in text
    assert 'clef_actions_total{action="timeout",category="scam",outcome="done"} 1' in text
    assert "synthetic" not in text


def _health_app(state: BotState, conn: Any) -> Any:
    return build_app(lambda: state, conn, interval_s=600, clock=lambda: NOW)


def test_healthz_is_503_while_the_gateway_is_down(tmp_path: Path) -> None:
    r = rig(tmp_path)
    state = {"up": False}

    async def scenario() -> tuple[int, int, int]:
        app = build_app(
            lambda: BotState(state["up"], None, 0, NOW, True),
            r.store.conn,
            interval_s=600,
            clock=lambda: NOW,
        )
        async with TestClient(TestServer(app)) as client:
            down = (await client.get("/healthz")).status
            live = (await client.get("/livez")).status
            state["up"] = True
            up = (await client.get("/healthz")).status
        return down, live, up

    assert run(scenario()) == (503, 200, 200)


def test_healthz_is_200_when_the_loop_finished_a_round_recently(tmp_path: Path) -> None:
    r = rig(tmp_path)

    async def scenario() -> tuple[int, str]:
        app = _health_app(BotState(True, None, 0, NOW, True), r.store.conn)
        async with TestClient(TestServer(app)) as client:
            response = await client.get("/healthz")
            return response.status, await response.text()

    assert run(scenario()) == (200, "ok\n")


def test_healthz_is_503_when_the_background_loop_has_ended(tmp_path: Path) -> None:
    r = rig(tmp_path)

    async def scenario() -> tuple[int, str]:
        app = _health_app(BotState(True, None, 0, NOW, False), r.store.conn)
        async with TestClient(TestServer(app)) as client:
            response = await client.get("/healthz")
            return response.status, await response.text()

    status, text = run(scenario())
    assert status == 503
    assert "loop" in text


def test_healthz_is_503_when_the_last_round_is_too_old(tmp_path: Path) -> None:
    r = rig(tmp_path)
    stale = NOW - timedelta(seconds=STALE_ROUNDS * 600 + 1)

    async def scenario() -> tuple[int, str]:
        app = _health_app(BotState(True, None, 0, stale, True), r.store.conn)
        async with TestClient(TestServer(app)) as client:
            response = await client.get("/healthz")
            return response.status, await response.text()

    status, text = run(scenario())
    assert status == 503
    assert "round" in text


# --- Config -----------------------------------------------------------------------------


def _config_with(tmp_path: Path, **extra: object) -> Path:
    doc = json.loads(BOT_EXAMPLE_CONFIG.read_text(encoding="utf-8")) | extra
    path = tmp_path / "bot.json"
    path.write_text(json.dumps(doc), encoding="utf-8")
    return path


def test_actions_are_off_unless_enabled(tmp_path: Path) -> None:
    config = load_config(_config_with(tmp_path))
    assert not config.actions.enabled
    assert config.health_port == 0


def test_actions_need_a_rules_link(tmp_path: Path) -> None:
    with pytest.raises(ConfigError, match="rules_url"):
        load_config(_config_with(tmp_path, actions={"enabled": True}))
    with pytest.raises(ConfigError, match="https"):
        load_config(
            _config_with(tmp_path, actions={"enabled": True, "rules_url": "http://x.invalid"})
        )
    config = load_config(
        _config_with(
            tmp_path,
            actions={"enabled": True, "rules_url": "https://x.invalid/rules"},
            health_port=6060,
        )
    )
    assert config.actions.enabled
    assert config.health_port == 6060


def test_the_disclosure_with_actions_says_warn_and_timeout_and_how_long(tmp_path: Path) -> None:
    from clef.care.disclosure import render_disclosure

    config = load_config(
        _config_with(tmp_path, actions={"enabled": True, "rules_url": "https://x.invalid/rules"})
    )
    text = render_disclosure(config)
    assert "**time out** the sender for up to 1 hour(s)" in text
    assert "**warning**" in text
    assert "never deletes messages, never kicks or bans anyone" in text
    assert "takes no action at all" in text
    assert "never deletes, times out" not in text


def test_the_disclosure_without_actions_is_the_tutorial_text(tmp_path: Path) -> None:
    from clef.care.disclosure import render_disclosure

    text = render_disclosure(load_config(_config_with(tmp_path)))
    assert "never deletes, times out, kicks or bans" in text

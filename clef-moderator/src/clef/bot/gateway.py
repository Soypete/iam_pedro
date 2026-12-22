"""The discord.py side: intents, permissions, and turning a message into ours.

This is the only module (with ``__main__``) that knows about discord.py. It reads
messages through the small ``MessageLike`` Protocol, so tests can drive it with
plain objects and no network.
"""

from __future__ import annotations

import asyncio
import logging
from collections.abc import Callable
from dataclasses import replace
from datetime import UTC, datetime, timedelta
from typing import Any, Protocol

import discord
from aiohttp import web

from ..actions.runner import ActionRunner
from ..actions.store import action_note
from ..ops.health import BotState, build_app, serve
from ..policy import SELF_HARM, SELF_HARM_RESOURCES, Band, Decision, Flag, Route
from ..review.cards import PHRASE_SOURCE, Card, build_card
from ..review.model import NewFlag
from ..review.service import ReviewService
from ..safety.never import NeverAutomateError, missing_permissions, permission_violations
from ..safety.outbox import ReviewOutbox
from ..safety.phrases import SelfHarmPhrases
from ..scoring.purge import purge, purge_cards
from ..scoring.queue import SqliteQueue
from ..scoring.scorer import Scorer, WindowReport
from .config import BotConfig
from .intake import IncomingMessage, Intake
from .review_ui import FlagButton, UndoButton

log = logging.getLogger("clef.bot.gateway")


def make_intents() -> discord.Intents:
    """Only what the bot needs. Message Content is privileged: enable it in the portal."""
    intents = discord.Intents.none()
    intents.guilds = True
    intents.guild_messages = True
    intents.message_content = True
    return intents


INVITE_PERMISSIONS = discord.Permissions(
    view_channel=True,
    read_message_history=True,
    send_messages=True,  # the review channel only (chapter 4)
    embed_links=True,  # flag cards are embeds (chapter 4)
    moderate_members=True,  # capped timeouts only, each authorized by Kei (deployment)
)
"""No Manage Messages, Kick or Ban: the only sanction the bot can apply is a timeout."""


def invite_url(application_id: int) -> str:
    return discord.utils.oauth_url(application_id, permissions=INVITE_PERMISSIONS, scopes=("bot",))


class _HasId(Protocol):
    @property
    def id(self) -> int: ...


class _Author(Protocol):
    @property
    def id(self) -> int: ...
    @property
    def bot(self) -> bool: ...


class MessageLike(Protocol):
    """The parts of ``discord.Message`` the bot reads."""

    @property
    def id(self) -> int: ...
    @property
    def content(self) -> str: ...
    @property
    def author(self) -> _Author: ...
    @property
    def guild(self) -> _HasId | None: ...
    @property
    def channel(self) -> _HasId: ...
    @property
    def webhook_id(self) -> int | None: ...
    @property
    def created_at(self) -> datetime: ...
    @property
    def jump_url(self) -> str: ...


def to_incoming(message: MessageLike) -> IncomingMessage:
    return IncomingMessage(
        message_id=message.id,
        guild_id=message.guild.id if message.guild is not None else None,
        channel_id=message.channel.id,
        author_id=message.author.id,
        author_is_bot=message.author.bot,
        is_webhook=message.webhook_id is not None,
        text=message.content,
        posted_at=message.created_at,
        jump_url=message.jump_url,
    )


class ReviewChannelError(RuntimeError):
    """The review channel id does not point at a channel the bot can post in."""


class _Member(Protocol):
    @property
    def guild_permissions(self) -> discord.Permissions: ...


class _Channel(Protocol):
    def permissions_for(self, member: Any, /) -> discord.Permissions: ...


class GuildLike(Protocol):
    """The parts of ``discord.Guild`` the permission check reads."""

    @property
    def me(self) -> _Member: ...
    def get_channel(self, channel_id: int, /) -> Any: ...


class ModeratorBot(discord.Client):
    """Reads watched channels, queues messages, posts flag cards to the review channel."""

    def __init__(
        self,
        config: BotConfig,
        intake: Intake,
        review: ReviewService,
        *,
        scorer: Scorer | None = None,
        phrases: SelfHarmPhrases | None = None,
        actions: ActionRunner | None = None,
        clock: Callable[[], datetime] = lambda: datetime.now(UTC),
    ) -> None:
        super().__init__(intents=make_intents(), allowed_mentions=discord.AllowedMentions.none())
        self.config = config
        self.intake = intake
        self.review = review
        self.scorer = scorer
        self.phrases = phrases
        self.actions = actions
        self._clock = clock
        self.gateway_connected = False
        self.last_window_at: datetime | None = None
        self.score_errors_total = 0
        self.last_round_at: datetime | None = None
        self._health: web.AppRunner | None = None
        self._last_purge: datetime | None = None
        self._loop_task: asyncio.Task[None] | None = None

    async def setup_hook(self) -> None:
        # Buttons on cards posted before a restart keep working from here on.
        self.add_dynamic_items(FlagButton, UndoButton)
        if self.config.health_port:
            app = build_app(
                self.state, self.review.store.conn, interval_s=self.config.scoring.interval_s
            )
            self._health = await serve(app, self.config.health_port)
            log.info("health and metrics on port %s", self.config.health_port)
        if self.actions is not None:
            try:
                await self.actions.register_tools()
                log.info("registered the Discord action tools with Kei")
            except Exception as err:  # fail closed: Kei denies unregistered tools anyway
                log.error("could not register tools with Kei; actions will be denied: %s", err)
        self._loop_task = asyncio.create_task(self._background())

    def state(self) -> BotState:
        return BotState(
            self.gateway_connected,
            self.last_window_at,
            self.score_errors_total,
            self.last_round_at,
            self._loop_task is not None and not self._loop_task.done(),
        )

    async def close(self) -> None:
        if self._loop_task is not None:
            self._loop_task.cancel()
        if self._health is not None:
            await self._health.cleanup()
        await super().close()

    async def _background(self) -> None:
        await self.wait_until_ready()
        while not self.is_closed():
            try:
                await self.tick(await self.review_channel())
            except (ReviewChannelError, discord.HTTPException) as err:
                log.error("tick failed: %s", err)
            except NeverAutomateError as err:
                log.critical("refused: %s", err)
            except Exception:
                log.exception("tick failed with an unexpected error; the loop keeps running")
            else:
                self.last_round_at = self._clock()
            await asyncio.sleep(self.config.scoring.interval_s)

    async def tick(self, channel: discord.abc.Messageable) -> WindowReport | None:
        """One round: score if this is a window, purge daily, post new cards, remind."""
        report = await self.scorer.run_window() if self.scorer is not None else None
        now = self._clock()
        if report is not None and report.ran:
            self.last_window_at = now
            # Dropped messages are scoring errors too: a drop after
            # MAX_ATTEMPTS failed windows is a message Clef never scored.
            self.score_errors_total += report.failed + report.dropped
        if self._last_purge is None or now - self._last_purge >= timedelta(days=1):
            result = purge(
                self.review.store.conn, now=now, retention_days=self.config.retention_days
            )

            async def clear_card(flag: Any) -> None:
                note = None
                if self.actions is not None:
                    logged = self.actions.logged(flag.flag_id)
                    note = action_note(logged) if logged is not None else None
                await self._outbox(channel).clear_card(
                    flag.card_message_id, build_card(flag, self.config.owner_user_id, note)
                )

            pending = await purge_cards(self.review.store, clear_card)
            result = replace(result, cards_pending=pending)
            log.info("retention purge: %s", result.render())
            self._last_purge = now
        await self.post_pending(channel)
        await self.send_reminders(channel, now=now)
        return report

    def permission_problems(self, guild: GuildLike | None) -> list[str]:
        """Forbidden permissions the bot holds in the server or a configured channel."""
        if guild is None:
            return ["the configured server is not visible"]
        problems = [
            f"{name} (server-wide)" for name in permission_violations(guild.me.guild_permissions)
        ]
        for channel_id in (*self.config.watch_channels, self.config.review_channel_id):
            channel = guild.get_channel(channel_id)
            if channel is None:
                problems.append(f"channel {channel_id} is not visible")
                continue
            for name in permission_violations(channel.permissions_for(guild.me)):
                problems.append(f"{name} in channel {channel_id}")
        if self.actions is not None:
            problems.extend(
                f"missing {name} (server-wide; needed for actions)"
                for name in missing_permissions(guild.me.guild_permissions)
            )
        return problems

    async def on_disconnect(self) -> None:
        self.gateway_connected = False

    async def on_resumed(self) -> None:
        self.gateway_connected = True

    async def on_ready(self) -> None:
        problems = self.permission_problems(self.get_guild(self.config.guild_id))
        if problems:
            # Never-automate, enforced: the bot does not run holding powers it must not use.
            log.critical("stopping: the bot holds forbidden permissions: %s", "; ".join(problems))
            await self.close()
            return
        self.gateway_connected = True
        log.info(
            "connected as bot user %s; watching %d channel(s) in server %s",
            self.user.id if self.user else "?",
            len(self.config.watch_channels),
            self.config.guild_id,
        )
        # The background loop (started in setup_hook) scores and posts from here on.

    async def on_message(self, message: MessageLike) -> None:
        incoming = to_incoming(message)
        if self.intake.handle(incoming) is not None or self.phrases is None:
            return
        if self.phrases.match(incoming.text) is None:
            return
        await self._flag_self_harm_now(incoming)

    async def _flag_self_harm_now(self, message: IncomingMessage) -> None:
        """Don't wait for a scoring window: flag, ping the owner, score it first later."""
        assert message.guild_id is not None  # only queued (server) messages get here
        queue = self.intake.queue
        if isinstance(queue, SqliteQueue):
            queue.prioritize(message.message_id)
        self.review.store.add_flag(
            NewFlag(
                message_id=message.message_id,
                guild_id=message.guild_id,
                channel_id=message.channel_id,
                author_id=message.author_id,
                jump_url=message.jump_url,
                text=message.text,
                posted_at=message.posted_at,
                scored_at=self._clock(),
                decision=Decision(
                    Route.OWNER_PING, (Flag(SELF_HARM, Band.NEEDS_HUMAN, 1.0),), SELF_HARM_RESOURCES
                ),
                source=PHRASE_SOURCE,
            )
        )
        log.warning("message %s: self-harm phrase matched; posting now", message.message_id)
        try:
            await self.post_pending(await self.review_channel())
        except (ReviewChannelError, discord.HTTPException) as err:
            log.error("could not post the self-harm card now (next tick retries): %s", err)

    async def review_channel(self) -> discord.abc.Messageable:
        channel_id = self.config.review_channel_id
        channel = self.get_channel(channel_id) or await self.fetch_channel(channel_id)
        if not isinstance(channel, discord.abc.Messageable):
            raise ReviewChannelError(f"review channel {channel_id} is not a text channel")
        return channel

    def _outbox(self, channel: discord.abc.Messageable) -> ReviewOutbox:
        return ReviewOutbox(channel, self.config.review_channel_id, self.config.owner_user_id)

    async def post_pending(self, channel: discord.abc.Messageable) -> int:
        """Post a card for every flag without one, self-harm first. Returns how many."""
        outbox = self._outbox(channel)
        posted = 0
        for flag in self.review.store.unposted():
            note = None
            if self.actions is not None:
                # Act first (once per flag, logged), so the card can say what happened.
                logged = await self.actions.for_flag(flag)
                note = action_note(logged) if logged is not None else None
            card_id = await outbox.send_card(build_card(flag, self.config.owner_user_id, note))
            self.review.store.set_card_message(flag.flag_id, card_id, at=self._clock())
            log.info(
                "posted flag %s (route %s) as card %s", flag.flag_id, flag.route.value, card_id
            )
            posted += 1
        return posted

    async def undo_action(self, action_id: int, actor_id: int) -> tuple[bool, str, Card | None]:
        """The Undo button: reverse one action, then rebuild its card."""
        if self.actions is None:
            return False, "Actions are not set up.", None
        done, message = await self.actions.executor.undo(action_id, actor_id)
        original = self.actions.executor.log.get(action_id)
        flag = self.review.store.get(original.flag_id) if original is not None else None
        if flag is None or original is None:
            return done, message, None
        return done, message, build_card(flag, self.config.owner_user_id, action_note(original))

    async def send_reminders(
        self, channel: discord.abc.Messageable, *, now: datetime | None = None
    ) -> int:
        """Re-ping the owner about open self-harm cards, at most ``max_reminders`` each."""
        now = now or self._clock()
        safety = self.config.safety
        due = self.review.store.due_reminders(
            now, timedelta(seconds=safety.remind_after_s), safety.max_reminders
        )
        outbox = self._outbox(channel)
        for flag, card_id in due:
            link = (
                f"https://discord.com/channels/{self.config.guild_id}/"
                f"{self.config.review_channel_id}/{card_id}"
            )
            await outbox.send_owner_note(
                f"<@{self.config.owner_user_id}> reminder: possible self-harm flag "
                f"{flag.flag_id} is still open: {link}"
            )
            self.review.store.mark_reminded(flag.flag_id, now)
        return len(due)

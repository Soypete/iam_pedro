"""The discord.py side: intents, permissions, and turning a message into ours.

This is the only module (with ``__main__``) that knows about discord.py. It reads
messages through the small ``MessageLike`` Protocol, so tests can drive it with
plain objects and no network.
"""

from __future__ import annotations

import asyncio
import logging
from collections.abc import Callable
from datetime import UTC, datetime, timedelta
from typing import Any, Protocol

import discord

from ..policy import SELF_HARM, SELF_HARM_RESOURCES, Band, Decision, Flag, Route
from ..review.cards import PHRASE_SOURCE, build_card
from ..review.model import NewFlag
from ..review.service import ReviewService
from ..safety.never import NeverAutomateError, permission_violations
from ..safety.outbox import ReviewOutbox
from ..safety.phrases import SelfHarmPhrases
from ..scoring.purge import purge
from ..scoring.queue import SqliteQueue
from ..scoring.scorer import Scorer, WindowReport
from .config import BotConfig
from .intake import IncomingMessage, Intake
from .review_ui import FlagButton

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
)
"""No Manage Messages, Kick, Ban or Moderate Members: the bot can't act, by design."""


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
        clock: Callable[[], datetime] = lambda: datetime.now(UTC),
    ) -> None:
        super().__init__(intents=make_intents(), allowed_mentions=discord.AllowedMentions.none())
        self.config = config
        self.intake = intake
        self.review = review
        self.scorer = scorer
        self.phrases = phrases
        self._clock = clock
        self._last_purge: datetime | None = None
        self._loop_task: asyncio.Task[None] | None = None

    async def setup_hook(self) -> None:
        # Buttons on cards posted before a restart keep working from here on.
        self.add_dynamic_items(FlagButton)
        self._loop_task = asyncio.create_task(self._background())

    async def close(self) -> None:
        if self._loop_task is not None:
            self._loop_task.cancel()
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
            await asyncio.sleep(self.config.scoring.interval_s)

    async def tick(self, channel: discord.abc.Messageable) -> WindowReport | None:
        """One round: score if this is a window, purge daily, post new cards, remind."""
        report = await self.scorer.run_window() if self.scorer is not None else None
        now = self._clock()
        if self._last_purge is None or now - self._last_purge >= timedelta(days=1):
            result = purge(
                self.review.store.conn, now=now, retention_days=self.config.retention_days
            )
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
        return problems

    async def on_ready(self) -> None:
        problems = self.permission_problems(self.get_guild(self.config.guild_id))
        if problems:
            # Never-automate, enforced: the bot does not run holding powers it must not use.
            log.critical("stopping: the bot holds forbidden permissions: %s", "; ".join(problems))
            await self.close()
            return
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
            card_id = await outbox.send_card(build_card(flag, self.config.owner_user_id))
            self.review.store.set_card_message(flag.flag_id, card_id, at=self._clock())
            log.info(
                "posted flag %s (route %s) as card %s", flag.flag_id, flag.route.value, card_id
            )
            posted += 1
        return posted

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

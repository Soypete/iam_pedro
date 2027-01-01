"""Decide which messages to queue for scoring. No Discord types in here.

The pre-filter is cheap and deterministic: skip bots, webhooks, DMs, other
servers, channels we don't watch, and very short messages. Everything else goes
into the queue with its channel topic. Nothing is scored in this chapter.

Logs carry ids and reasons only, never message text.
"""

from __future__ import annotations

import logging
from collections import OrderedDict
from dataclasses import dataclass
from datetime import datetime
from enum import Enum
from typing import Protocol

from .config import BotConfig

log = logging.getLogger("clef.bot.intake")


@dataclass(frozen=True)
class IncomingMessage:
    """What the bot keeps from a Discord message."""

    message_id: int
    guild_id: int | None
    channel_id: int
    author_id: int
    author_is_bot: bool
    is_webhook: bool
    text: str
    posted_at: datetime
    jump_url: str


@dataclass(frozen=True)
class QueuedMessage:
    message: IncomingMessage
    channel_topic: str


class Enqueued(Enum):
    NEW = "new"
    DUPLICATE = "duplicate"
    FULL = "full"


class MessageQueue(Protocol):
    def put(self, message: IncomingMessage, channel_topic: str) -> Enqueued: ...


class MemoryQueue:
    """A bounded in-memory queue, keyed by message id. Chapter 5 swaps in SQLite."""

    def __init__(self, max_size: int) -> None:
        self.max_size = max_size
        self._jobs: OrderedDict[int, QueuedMessage] = OrderedDict()

    def put(self, message: IncomingMessage, channel_topic: str) -> Enqueued:
        if message.message_id in self._jobs:
            return Enqueued.DUPLICATE
        if len(self._jobs) >= self.max_size:
            return Enqueued.FULL
        self._jobs[message.message_id] = QueuedMessage(message, channel_topic)
        return Enqueued.NEW

    def items(self) -> list[QueuedMessage]:
        return list(self._jobs.values())


class Skip(Enum):
    BOT_AUTHOR = "bot author"
    WEBHOOK = "webhook"
    NOT_IN_GUILD = "not in a server"
    OTHER_GUILD = "another server"
    NOT_WATCHED = "channel not watched"
    TOO_SHORT = "too short"
    DUPLICATE = "already queued"
    QUEUE_FULL = "queue full"
    NOT_DISCLOSED = "channel not disclosed yet"


def folded(text: str) -> str:
    return " ".join(text.split())


class Intake:
    def __init__(self, config: BotConfig, queue: MessageQueue) -> None:
        self._config = config
        self._queue = queue

    @property
    def queue(self) -> MessageQueue:
        return self._queue

    def check(self, message: IncomingMessage) -> Skip | None:
        """The pre-filter alone: why this message would be skipped, or None."""
        if message.author_is_bot and message.author_id not in self._config.test_bot_authors:
            return Skip.BOT_AUTHOR
        if message.is_webhook:
            return Skip.WEBHOOK
        if message.guild_id is None:
            return Skip.NOT_IN_GUILD
        if message.guild_id != self._config.guild_id:
            return Skip.OTHER_GUILD
        if message.channel_id not in self._config.watch_channels:
            return Skip.NOT_WATCHED
        disclosed = self._config.disclosures.get(message.channel_id)
        if disclosed is None or message.posted_at.date() < disclosed:
            return Skip.NOT_DISCLOSED
        if len(folded(message.text)) < self._config.min_length:
            return Skip.TOO_SHORT
        return None

    def handle(self, message: IncomingMessage) -> Skip | None:
        """Queue the message, or return why it was skipped."""
        reason = self.check(message)
        if reason is None:
            topic = self._config.watch_channels[message.channel_id]
            result = self._queue.put(message, topic)
            if result is Enqueued.DUPLICATE:
                reason = Skip.DUPLICATE
            elif result is Enqueued.FULL:
                reason = Skip.QUEUE_FULL
                log.warning("queue full: dropped message %s", message.message_id)
        if reason is None:
            log.info("queued message %s from channel %s", message.message_id, message.channel_id)
        else:
            log.debug("skipped message %s: %s", message.message_id, reason.value)
        return reason

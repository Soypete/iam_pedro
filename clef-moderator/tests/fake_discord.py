"""A fake Discord layer: plain objects with the attributes the bot reads.

Nothing here opens a socket. The bot code reads messages through small
Protocols, so these stand in for ``discord.Message`` in tests.
"""

from __future__ import annotations

from dataclasses import dataclass, field
from datetime import UTC, datetime

from .helpers import GUILD_ID, MEMBER_USER_ID, WATCHED_CHANNEL_ID

POSTED_AT = datetime(2026, 11, 23, 12, 0, 0, tzinfo=UTC)


@dataclass
class FakeUser:
    id: int = MEMBER_USER_ID
    bot: bool = False


@dataclass
class FakeGuild:
    id: int = GUILD_ID


@dataclass
class FakeChannel:
    id: int = WATCHED_CHANNEL_ID


@dataclass
class FakeMessage:
    """Only synthetic text goes in here."""

    content: str
    id: int = 900000000000000001
    author: FakeUser = field(default_factory=FakeUser)
    guild: FakeGuild | None = field(default_factory=FakeGuild)
    channel: FakeChannel = field(default_factory=FakeChannel)
    webhook_id: int | None = None
    created_at: datetime = POSTED_AT

    @property
    def jump_url(self) -> str:
        guild = self.guild.id if self.guild else "@me"
        return f"https://discord.com/channels/{guild}/{self.channel.id}/{self.id}"

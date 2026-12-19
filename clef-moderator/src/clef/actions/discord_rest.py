"""The only code that changes anything in a member channel or on a member.

Two Discord REST calls, and no others (a source-scan test pins this):

- ``PATCH /guilds/{g}/members/{u}`` with **only** ``communication_disabled_until``
  (set a timeout, or clear it with ``null``);
- ``POST /channels/{c}/messages`` as a reply to one message, mentioning only its
  author (a warning or its retraction).

It uses discord.py's own HTTP client (``client.http``), so the token and rate
limits are handled the same way as the rest of the bot.
"""

from __future__ import annotations

from datetime import datetime, timedelta
from typing import Any, Protocol

from discord.http import HTTPClient
from discord.http import Route as DiscordRoute

from .model import MAX_TIMEOUT_S


class DiscordActions(Protocol):
    async def set_timeout(
        self, guild_id: int, user_id: int, until: datetime | None, reason: str
    ) -> None: ...

    async def warning_reply(
        self, channel_id: int, message_id: int, user_id: int, text: str
    ) -> int: ...


class DiscordRest:
    def __init__(self, http: HTTPClient, now: Any) -> None:
        self._http = http
        self._now = now

    async def set_timeout(
        self, guild_id: int, user_id: int, until: datetime | None, reason: str
    ) -> None:
        if until is not None and until - self._now() > timedelta(seconds=MAX_TIMEOUT_S + 60):
            raise ValueError("refusing a timeout past the hard cap")
        await self._http.request(
            DiscordRoute(
                "PATCH", "/guilds/{guild_id}/members/{user_id}", guild_id=guild_id, user_id=user_id
            ),
            json={"communication_disabled_until": until.isoformat() if until else None},
            reason=reason[:500],
        )

    async def warning_reply(self, channel_id: int, message_id: int, user_id: int, text: str) -> int:
        data = await self._http.request(
            DiscordRoute("POST", "/channels/{channel_id}/messages", channel_id=channel_id),
            json={
                "content": text[:2000],
                "message_reference": {
                    "message_id": str(message_id),
                    "fail_if_not_exists": False,
                },
                "allowed_mentions": {"parse": [], "users": [str(user_id)], "replied_user": False},
            },
        )
        return int(data["id"])

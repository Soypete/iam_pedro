"""The only code that sends messages. Review channel only; mentions only the owner."""

from __future__ import annotations

import discord

from ..bot.review_ui import to_embed, to_view
from ..review.cards import Card
from .never import NeverAutomateError


class ReviewOutbox:
    def __init__(
        self, channel: discord.abc.Messageable, review_channel_id: int, owner_user_id: int
    ) -> None:
        self._channel = channel
        self._review_channel_id = review_channel_id
        self._owner_user_id = owner_user_id

    def _check_channel(self) -> None:
        channel_id = getattr(self._channel, "id", None)
        if channel_id != self._review_channel_id:
            raise NeverAutomateError(
                f"refusing to post outside the review channel (got channel {channel_id})"
            )

    def _mentions(self, ping_user_id: int | None) -> discord.AllowedMentions:
        if ping_user_id is None:
            return discord.AllowedMentions.none()
        if ping_user_id != self._owner_user_id:
            raise NeverAutomateError("refusing to mention anyone but the owner")
        return discord.AllowedMentions(
            everyone=False, roles=False, replied_user=False, users=[discord.Object(ping_user_id)]
        )

    async def send_card(self, card: Card) -> int:
        self._check_channel()
        mentions = self._mentions(card.ping_user_id)
        sent = await self._channel.send(
            card.content, embed=to_embed(card), view=to_view(card), allowed_mentions=mentions
        )
        return int(sent.id)

    async def clear_card(self, message_id: int, card: Card) -> None:
        """Edit our own review message; a deleted message is already clear."""
        self._check_channel()
        try:
            message = await self._channel.fetch_message(message_id)
            await message.edit(
                content=card.content,
                embed=to_embed(card),
                view=to_view(card),
                allowed_mentions=discord.AllowedMentions.none(),
            )
        except discord.NotFound:
            return

    async def send_owner_note(self, text: str) -> int:
        """A plain note in the review channel that pings the owner (reminders)."""
        self._check_channel()
        sent = await self._channel.send(text, allowed_mentions=self._mentions(self._owner_user_id))
        return int(sent.id)

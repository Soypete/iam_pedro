"""Flag cards as Discord embeds, and buttons that keep working after a restart.

``FlagButton`` is a ``discord.ui.DynamicItem``: discord.py matches any clicked
button whose ``custom_id`` fits the template (``mod:approve:42``) and rebuilds the
item from it. So no view has to be kept in memory, and cards posted before a
restart still work once the bot has called ``add_dynamic_items(FlagButton)``.
"""

from __future__ import annotations

import logging
import re
from typing import Any

import discord

from ..actions.runner import ActionRunner
from ..actions.store import action_note
from ..review.cards import UNDO_TEMPLATE, Card, build_card
from ..review.model import CUSTOM_ID_TEMPLATE, Action, Outcome
from ..review.service import ReviewService

log = logging.getLogger("clef.bot.review")

_STYLES = {
    "primary": discord.ButtonStyle.primary,
    "secondary": discord.ButtonStyle.secondary,
    "danger": discord.ButtonStyle.danger,
}


class FlagButton(
    discord.ui.DynamicItem[discord.ui.Button[discord.ui.View]],
    template=CUSTOM_ID_TEMPLATE,
):
    def __init__(
        self,
        action: Action,
        flag_id: int,
        *,
        label: str | None = None,
        style: discord.ButtonStyle = discord.ButtonStyle.secondary,
    ) -> None:
        super().__init__(
            discord.ui.Button(
                label=label or action.label,
                style=style,
                custom_id=f"mod:{action.value}:{flag_id}",
            )
        )
        self.action = action
        self.flag_id = flag_id

    @classmethod
    async def from_custom_id(
        cls,
        interaction: discord.Interaction[Any],
        item: discord.ui.Item[Any],
        match: re.Match[str],
        /,
    ) -> FlagButton:
        return cls(Action(match["action"]), int(match["flag_id"]))

    async def callback(self, interaction: discord.Interaction[Any]) -> None:
        review = getattr(interaction.client, "review", None)
        if not isinstance(review, ReviewService):
            await interaction.response.send_message("Review is not set up.", ephemeral=True)
            return
        result = review.handle_click(interaction.user.id, self.action, self.flag_id)
        log.info(
            "click flag=%s action=%s actor=%s outcome=%s",
            self.flag_id,
            self.action.value,
            interaction.user.id,
            result.outcome.value,
        )
        if result.outcome is Outcome.RECORDED and result.flag is not None:
            # Keep the logged action (and its Undo) on the card after the decision.
            note = None
            actions = getattr(interaction.client, "actions", None)
            if isinstance(actions, ActionRunner):
                logged = actions.logged(self.flag_id)
                note = action_note(logged) if logged is not None else None
            card = build_card(result.flag, review.owner_user_id, note)
            await interaction.response.edit_message(embed=to_embed(card), view=to_view(card))
        else:
            await interaction.response.send_message(result.reply, ephemeral=True)


class UndoButton(
    discord.ui.DynamicItem[discord.ui.Button[discord.ui.View]],
    template=UNDO_TEMPLATE,
):
    """Reverse the bot's action (clear a timeout, retract a warning). Owner only."""

    def __init__(self, action_id: int, *, label: str = "Undo") -> None:
        super().__init__(
            discord.ui.Button(
                label=label, style=discord.ButtonStyle.primary, custom_id=f"act:undo:{action_id}"
            )
        )
        self.action_id = action_id

    @classmethod
    async def from_custom_id(
        cls,
        interaction: discord.Interaction[Any],
        item: discord.ui.Item[Any],
        match: re.Match[str],
        /,
    ) -> UndoButton:
        return cls(int(match["action_id"]))

    async def callback(self, interaction: discord.Interaction[Any]) -> None:
        undo = getattr(interaction.client, "undo_action", None)
        owner = getattr(getattr(interaction.client, "config", None), "owner_user_id", None)
        if undo is None:
            await interaction.response.send_message("Actions are not set up.", ephemeral=True)
            return
        if interaction.user.id != owner:
            await interaction.response.send_message(
                "Only the owner can undo an action.", ephemeral=True
            )
            return
        # Kei and Discord may take longer than Discord's 3 s reply window.
        await interaction.response.defer()
        done, message, card = await undo(self.action_id, interaction.user.id)
        log.info(
            "undo click action=%s actor=%s done=%s: %s",
            self.action_id,
            interaction.user.id,
            done,
            message,
        )
        if card is not None:
            await interaction.edit_original_response(embed=to_embed(card), view=to_view(card))


def to_embed(card: Card) -> discord.Embed:
    embed = discord.Embed(
        title=card.title, description=card.description, colour=discord.Colour(card.colour)
    )
    for name, value in card.fields:
        embed.add_field(name=name, value=value[:1024], inline=False)
    embed.set_footer(text=card.footer)
    return embed


def to_view(card: Card) -> discord.ui.View:
    """A persistent view (no timeout). Needs a running event loop, like any View."""
    view = discord.ui.View(timeout=None)
    for button in card.buttons:
        undo = re.fullmatch(UNDO_TEMPLATE, button.custom_id)
        if undo is not None:
            view.add_item(UndoButton(int(undo["action_id"]), label=button.label))
            continue
        match = re.fullmatch(CUSTOM_ID_TEMPLATE, button.custom_id)
        if match is None:
            raise ValueError(f"bad custom_id {button.custom_id!r}")
        view.add_item(
            FlagButton(
                Action(match["action"]),
                int(match["flag_id"]),
                label=button.label,
                style=_STYLES[button.style],
            )
        )
    return view


def mentions_for(card: Card) -> discord.AllowedMentions:
    """Nobody, except the owner on a self-harm card."""
    if card.ping_user_id is None:
        return discord.AllowedMentions.none()
    return discord.AllowedMentions(
        everyone=False, roles=False, replied_user=False, users=[discord.Object(card.ping_user_id)]
    )

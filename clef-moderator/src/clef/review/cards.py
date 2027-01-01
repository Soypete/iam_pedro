"""What a flag card says, as plain data. ``clef.bot.review_ui`` turns it into Discord objects.

Message text is untrusted: it is cut short, folded onto one line, and escaped so
it can't ping anyone or break the card's formatting.
"""

from __future__ import annotations

import re
from dataclasses import dataclass
from datetime import datetime

from ..policy import SELF_HARM_RESOURCES, Band, Flag, Route
from .model import Action, StoredFlag, custom_id

MAX_EXCERPT = 1000
COLOUR_SELF_HARM = 0x8E44AD
COLOUR_LIKELY = 0xE67E22
COLOUR_NEEDS_HUMAN = 0xF1C40F
COLOUR_DECIDED = 0x95A5A6
FOOTER = "No action has been taken. A person decides; the bot never deletes, kicks or bans."
FOOTER_ACTED = (
    "The bot acted (Kei-authorized, temporary). Undo reverses it. It never deletes, kicks or bans."
)
UNDO_TEMPLATE = r"act:undo:(?P<action_id>[1-9][0-9]{0,17})\Z"


def undo_custom_id(action_id: int) -> str:
    return f"act:undo:{action_id}"


@dataclass(frozen=True)
class ActionNote:
    """What the bot did (or declined to do) for a flag, as the card shows it."""

    action_id: int
    text: str
    """One line, ids only, e.g. "timeout 1 h: done (Kei span ...)"."""
    acted: bool
    """True if something actually changed in Discord."""
    undoable: bool


RESOURCES_FIELD = "Resources for you (do not auto-send)"

_STYLE = {
    Action.APPROVE: "danger",
    Action.DISMISS: "secondary",
    Action.HANDLED: "primary",
    Action.NOT_SELF_HARM: "secondary",
}
_BAND_TEXT = {Band.LIKELY: "likely", Band.NEEDS_HUMAN: "needs a human look"}
_MARKDOWN = re.compile(r"([\\*_~|`>#\[\]])")


@dataclass(frozen=True)
class Button:
    label: str
    custom_id: str
    style: str
    """One of: primary, secondary, danger."""


@dataclass(frozen=True)
class Card:
    content: str | None
    """Plain text above the embed; only set when the owner is pinged."""
    ping_user_id: int | None
    title: str
    colour: int
    description: str
    fields: tuple[tuple[str, str], ...]
    footer: str
    buttons: tuple[Button, ...]


def quote_untrusted(text: str) -> str:
    folded = " ".join(text.split())
    cut = folded[:MAX_EXCERPT] + ("..." if len(folded) > MAX_EXCERPT else "")
    escaped = _MARKDOWN.sub(r"\\\1", cut)
    # A zero-width space after @ and < stops mentions such as @everyone or <@&id>.
    escaped = escaped.replace("@", "@​").replace("<", "<​")
    return "> " + escaped


def _when(value: datetime) -> str:
    return value.strftime("%Y-%m-%d %H:%M UTC")


def _flag_line(flag: Flag) -> str:
    return f"{flag.category}: {_BAND_TEXT[flag.band]} ({flag.value:.2f})"


PHRASE_SOURCE = "phrase"
THREAT_SOURCE = "threat_phrase"


def _flags_text(flag: StoredFlag) -> str:
    if flag.source == PHRASE_SOURCE:
        return "self_harm: the phrase check matched; Clef has not scored it yet"
    if flag.source == THREAT_SOURCE:
        # The matcher is binary; the card shows no made-up score.
        return "harassment: the threat phrase check matched; Clef did not flag it"
    return "\n".join(_flag_line(f) for f in flag.flags)


def _title(flag: StoredFlag) -> str:
    if flag.route is Route.OWNER_PING:
        return "Possible self-harm: please look first"
    top = flag.flags[0]
    return f"Flag: {top.category} ({_BAND_TEXT[top.band]})"


def _colour(flag: StoredFlag) -> int:
    if flag.decision is not None:
        return COLOUR_DECIDED
    if flag.route is Route.OWNER_PING:
        return COLOUR_SELF_HARM
    return COLOUR_LIKELY if flag.flags[0].band is Band.LIKELY else COLOUR_NEEDS_HUMAN


def build_card(flag: StoredFlag, owner_user_id: int, note: ActionNote | None = None) -> Card:
    self_harm = flag.route is Route.OWNER_PING
    description = (
        quote_untrusted(flag.text)
        if flag.text is not None
        else "(message text deleted under the retention rule)"
    )
    fields: list[tuple[str, str]] = [
        ("Flags", _flags_text(flag)),
        ("Channel", f"<#{flag.channel_id}>"),
        ("Message", flag.jump_url),
        ("Posted", _when(flag.posted_at)),
        ("Scored", _when(flag.scored_at)),
        ("Source", flag.source),
    ]
    if self_harm:
        fields.append((RESOURCES_FIELD, "\n".join(SELF_HARM_RESOURCES)))
    if note is not None:
        fields.append(("Action", note.text))
    title = _title(flag)
    buttons: tuple[Button, ...] = ()
    if flag.decision is not None:
        title = f"{flag.decision.past}: {title}"
        at = _when(flag.decided_at) if flag.decided_at else "?"
        fields.append(("Decision", f"{flag.decision.past} by <@{flag.decided_by}> at {at}"))
    else:
        buttons = tuple(
            Button(action.label, custom_id(action, flag.flag_id), _STYLE[action])
            for action in flag.actions
        )
    if note is not None and note.undoable:
        buttons = (*buttons, Button("Undo", undo_custom_id(note.action_id), "primary"))
    ping = owner_user_id if self_harm and flag.decision is None else None
    content = (
        f"<@{owner_user_id}> possible self-harm flag. Please look first; "
        "the bot has not contacted anyone."
        if ping
        else None
    )
    return Card(
        content=content,
        ping_user_id=ping,
        title=title,
        colour=_colour(flag),
        description=description,
        fields=tuple(fields),
        footer=FOOTER_ACTED if note is not None and note.acted else FOOTER,
        buttons=buttons,
    )

"""The review vocabulary: flags, the four buttons, and what a click can lead to.

There is no action here that touches a member or a message. The only things a
moderator can record are a judgement (approve, dismiss, handled, not self-harm).
"""

from __future__ import annotations

from dataclasses import dataclass
from datetime import datetime
from enum import Enum

from ..policy import Decision, Flag, Route


class Action(Enum):
    APPROVE = "approve"
    """Yes, this needs a human to act (the human acts, not the bot)."""
    DISMISS = "dismiss"
    """False alarm."""
    HANDLED = "handled"
    """Self-harm flag: the moderator has looked and reached out as they see fit."""
    NOT_SELF_HARM = "not_self_harm"

    @property
    def label(self) -> str:
        return _LABELS[self][0]

    @property
    def past(self) -> str:
        return _LABELS[self][1]


_LABELS = {
    Action.APPROVE: ("Approve", "Approved"),
    Action.DISMISS: ("Dismiss", "Dismissed"),
    Action.HANDLED: ("Handled", "Handled"),
    Action.NOT_SELF_HARM: ("Not self-harm", "Marked not self-harm"),
}

ACTIONS_FOR_ROUTE: dict[Route, tuple[Action, ...]] = {
    Route.REVIEW: (Action.APPROVE, Action.DISMISS),
    Route.OWNER_PING: (Action.HANDLED, Action.NOT_SELF_HARM),
}

CUSTOM_ID_TEMPLATE = (
    r"mod:(?P<action>approve|dismiss|handled|not_self_harm):(?P<flag_id>[1-9][0-9]{0,17})\Z"
)
"""Button ids look like ``mod:approve:42``. Discord allows up to 100 characters."""


def custom_id(action: Action, flag_id: int) -> str:
    return f"mod:{action.value}:{flag_id}"


class Outcome(Enum):
    RECORDED = "recorded"
    NOT_OWNER = "not_owner"
    ALREADY_DECIDED = "already_decided"
    UNKNOWN_FLAG = "unknown_flag"
    WRONG_ACTION = "wrong_action"


@dataclass(frozen=True)
class NewFlag:
    """A message the policy routed to a human, with its text, before it is stored."""

    message_id: int
    guild_id: int
    channel_id: int
    author_id: int
    jump_url: str
    text: str
    posted_at: datetime
    scored_at: datetime
    decision: Decision
    source: str = "clef"

    @property
    def dedupe_key(self) -> str:
        return f"{self.source}:{self.message_id}"


@dataclass(frozen=True)
class StoredFlag:
    flag_id: int
    message_id: int
    guild_id: int
    channel_id: int
    author_id: int
    jump_url: str
    text: str | None
    """None once the retention rule has deleted it."""
    posted_at: datetime
    scored_at: datetime
    route: Route
    flags: tuple[Flag, ...]
    source: str
    card_message_id: int | None
    decision: Action | None
    decided_by: int | None
    decided_at: datetime | None

    @property
    def actions(self) -> tuple[Action, ...]:
        return ACTIONS_FOR_ROUTE[self.route]


@dataclass(frozen=True)
class Attempt:
    flag_id: int
    actor_id: int
    action: Action
    outcome: Outcome
    at: datetime

"""The only moderation actions this bot may take, and the limits on them.

The tutorial bot never acted. This deployment may do exactly two things, both
temporary or retractable, and both only after Kei authorizes them:

- **warn**: reply to the flagged message with a short neutral notice;
- **timeout**: a Discord member timeout, capped at ``MAX_TIMEOUT_S``.

Each can be undone from the review card: a timeout is cleared, and a warning is
retracted by a second reply. Bans, kicks, deletes, role changes, DMs and
temp-bans are not in ``ActionKind`` at all, so no code path can express them.
"""

from __future__ import annotations

from dataclasses import dataclass
from enum import Enum

MAX_TIMEOUT_S = 24 * 60 * 60
"""Hard cap, in code. Discord allows 28 days; this bot never comes near it."""


class ActionKind(Enum):
    WARN = "warn"
    TIMEOUT = "timeout"
    CLEAR_TIMEOUT = "clear_timeout"
    """Undo of a timeout."""
    RETRACT_WARNING = "retract_warning"
    """Undo of a warning: a second reply saying the warning was withdrawn."""


ALLOWED_ACTIONS = frozenset(ActionKind)
"""Everything the executor will run. A test pins this set."""

AUTOMATIC_ACTIONS = frozenset({ActionKind.WARN, ActionKind.TIMEOUT})
"""What the planner may choose. Undo kinds come only from an owner's click."""

UNDO_OF = {
    ActionKind.WARN: ActionKind.RETRACT_WARNING,
    ActionKind.TIMEOUT: ActionKind.CLEAR_TIMEOUT,
}


class ActionRefusedError(RuntimeError):
    """The executor refused before asking Kei or Discord. Nothing was sent."""


@dataclass(frozen=True)
class PlannedAction:
    """One action the policy chose for one flag, before Kei or Discord see it."""

    kind: ActionKind
    category: str
    flag_id: int
    guild_id: int
    channel_id: int
    message_id: int
    user_id: int
    duration_s: int = 0
    """Timeouts only; 0 for every other kind."""
    reason: str = ""
    """Why the policy chose it, for the card and the log (no message text)."""

    def __post_init__(self) -> None:
        check_limits(self.kind, self.duration_s)


def check_limits(kind: ActionKind, duration_s: int) -> None:
    """Raise ``ActionRefusedError`` for anything outside the allow-list or the cap."""
    if kind not in ALLOWED_ACTIONS:
        raise ActionRefusedError(f"action {kind!r} is not allowed")
    if kind is ActionKind.TIMEOUT:
        if isinstance(duration_s, bool) or not isinstance(duration_s, int):
            raise ActionRefusedError("timeout duration must be whole seconds")
        if not 60 <= duration_s <= MAX_TIMEOUT_S:
            raise ActionRefusedError(
                f"timeout of {duration_s}s is outside 60..{MAX_TIMEOUT_S}s (the hard cap)"
            )
    elif duration_s != 0:
        raise ActionRefusedError(f"{kind.value} takes no duration")

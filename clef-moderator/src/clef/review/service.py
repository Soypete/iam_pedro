"""Handle a button click: check who clicked, record the decision, log the attempt.

The owner check is plain code here. Hiding the channel from others is a second
layer, not the authorisation.
"""

from __future__ import annotations

from collections.abc import Callable
from dataclasses import dataclass
from datetime import UTC, datetime

from .model import Action, Outcome, StoredFlag
from .store import ReviewStore

_REPLIES = {
    Outcome.RECORDED: "Recorded.",
    Outcome.NOT_OWNER: "Only the configured moderator can decide flags. Nothing was changed.",
    Outcome.ALREADY_DECIDED: "This flag was already decided. Nothing was changed.",
    Outcome.UNKNOWN_FLAG: "This flag is not in the decision log. Nothing was changed.",
    Outcome.WRONG_ACTION: "That button does not fit this flag. Nothing was changed.",
}


@dataclass(frozen=True)
class ClickResult:
    outcome: Outcome
    flag: StoredFlag | None
    reply: str


class ReviewService:
    def __init__(
        self,
        store: ReviewStore,
        owner_user_id: int,
        clock: Callable[[], datetime] = lambda: datetime.now(UTC),
    ) -> None:
        self.store = store
        self.owner_user_id = owner_user_id
        self._clock = clock

    def _decide(self, actor_id: int, action: Action, flag_id: int) -> Outcome:
        if actor_id != self.owner_user_id:
            return Outcome.NOT_OWNER
        flag = self.store.get(flag_id)
        if flag is None:
            return Outcome.UNKNOWN_FLAG
        if action not in flag.actions:
            return Outcome.WRONG_ACTION
        return self.store.record_decision(flag_id, actor_id, action, self._clock())

    def handle_click(self, actor_id: int, action: Action, flag_id: int) -> ClickResult:
        outcome = self._decide(actor_id, action, flag_id)
        self.store.log_attempt(flag_id, actor_id, action, outcome, self._clock())
        return ClickResult(outcome, self.store.get(flag_id), _REPLIES[outcome])

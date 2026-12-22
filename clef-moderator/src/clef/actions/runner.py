"""Glue for the bot: for one stored flag, plan and (maybe) execute an action."""

from __future__ import annotations

from collections.abc import Awaitable, Callable
from datetime import datetime
from typing import Any

from ..review.model import StoredFlag
from .executor import ActionExecutor
from .plan import PriorLikely, plan_action
from .policy import ActionPolicy
from .store import LoggedAction


class ActionRunner:
    def __init__(
        self,
        policy: ActionPolicy,
        executor: ActionExecutor,
        prior_likely: PriorLikely,
        clock: Callable[[], datetime],
        register: Callable[[], Awaitable[Any]] | None = None,
    ) -> None:
        self.policy = policy
        self._register = register
        self.executor = executor
        self._prior = prior_likely
        self._clock = clock

    async def for_flag(self, flag: StoredFlag) -> LoggedAction | None:
        """The action already tried for this flag, or a new try, or None (card only)."""
        existing = self.executor.log.for_flag(flag.flag_id)
        if existing is not None:
            return existing
        planned = plan_action(flag, self.policy, self._prior, self._clock())
        if planned is None:
            return None
        return await self.executor.execute(planned)

    async def register_tools(self) -> None:
        if self._register is not None:
            await self._register()

    def logged(self, flag_id: int) -> LoggedAction | None:
        return self.executor.log.for_flag(flag_id)

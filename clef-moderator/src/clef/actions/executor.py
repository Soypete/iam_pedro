"""Run one planned action: re-check the limits, ask Kei, call Discord, log it.

Nothing reaches Discord unless all of these hold, in order:

1. the kind is an automatic one (warn, timeout) and within the hard cap;
2. the category is not self-harm;
3. no action was tried for this flag before (one try per flag, no retries; a leftover
   ``started`` row from a crash counts as the try);
4. a warning to the same member is not within ``warn_min_interval_s``;
5. Kei permits it for the ``clef-moderator`` service principal.

Undo runs the same path for the reverse action, and only for the owner's click.
"""

from __future__ import annotations

import logging
from collections.abc import Callable
from dataclasses import replace
from datetime import datetime, timedelta

from ..policy import SELF_HARM
from .discord_rest import DiscordActions
from .kei import Authorizer, AuthzResult
from .model import (
    AUTOMATIC_ACTIONS,
    UNDO_OF,
    ActionKind,
    ActionRefusedError,
    PlannedAction,
    check_limits,
)
from .store import ActionLog, LoggedAction

log = logging.getLogger("clef.actions")

WARNING_TEMPLATE = (
    "<@{user_id}> the server's moderation helper flagged this message as possible "
    "{category}. Please check the server rules: {rules_url}. A moderator will review it."
)
RETRACTION_TEMPLATE = (
    "<@{user_id}> a moderator withdrew the earlier notice on this message. Sorry for the trouble."
)


class ActionExecutor:
    def __init__(
        self,
        log_: ActionLog,
        authorizer: Authorizer,
        discord: DiscordActions,
        *,
        owner_user_id: int,
        rules_url: str,
        warn_min_interval_s: int,
        clock: Callable[[], datetime],
    ) -> None:
        self.log = log_
        self._authorizer = authorizer
        self._discord = discord
        self._owner = owner_user_id
        self._rules_url = rules_url
        self._warn_gap = timedelta(seconds=warn_min_interval_s)
        self._clock = clock

    def _refuse(self, action: PlannedAction, why: str) -> int:
        log.warning("refused %s for flag %s: %s", action.kind.value, action.flag_id, why)
        refused = replace(action, reason=f"{action.reason}; refused: {why}")
        return self.log.record(refused, "refused", self._clock())

    async def execute(self, action: PlannedAction) -> LoggedAction:
        """Try the automatic action for one flag. Always logs; never raises for a deny."""
        existing = self.log.for_flag(action.flag_id)
        if existing is not None:
            return existing
        if action.kind not in AUTOMATIC_ACTIONS:
            raise ActionRefusedError(f"{action.kind.value} is not an automatic action")
        if action.category == SELF_HARM:
            raise ActionRefusedError("self-harm is never actioned")
        check_limits(action.kind, action.duration_s)
        now = self._clock()
        if action.kind is ActionKind.WARN:
            last = self.log.last_warning_at(action.user_id)
            if last is not None and now - last < self._warn_gap:
                return self._get(self._refuse(action, "warning rate limit"))
        authz = await self._authorizer.authorize(action)
        return self._get(await self._run(action, authz, now))

    async def undo(self, action_id: int, actor_id: int) -> tuple[bool, str]:
        """Reverse a done action. Owner only. Returns (done, message for the clicker)."""
        if actor_id != self._owner:
            return False, "Only the owner can undo an action."
        original = self.log.get(action_id)
        if original is None or original.undo_of is not None:
            return False, "Unknown action."
        if original.outcome != "done":
            return False, "Nothing to undo: the action did not happen."
        if original.undone_by is not None:
            return False, "Already undone."
        if self.log.has_started_undo(action_id):
            return False, "Previous undo result unknown; check Discord."
        reverse = PlannedAction(
            kind=UNDO_OF[original.kind],
            category=original.category,
            flag_id=original.flag_id,
            guild_id=original.guild_id,
            channel_id=original.channel_id,
            message_id=original.message_id,
            user_id=original.user_id,
            duration_s=0,
            reason=f"undo of action {action_id} by the owner",
        )
        authz = await self._authorizer.authorize(reverse)
        undo_id = await self._run(reverse, authz, self._clock(), undo_of=action_id, actor=actor_id)
        result = self.log.get(undo_id)
        assert result is not None
        if result.outcome == "done":
            return True, f"Undone ({reverse.kind.value})."
        return False, f"Undo not done: {result.outcome} ({result.kei_reason or '-'})."

    async def _run(
        self,
        action: PlannedAction,
        authz: AuthzResult,
        now: datetime,
        *,
        undo_of: int | None = None,
        actor: int | None = None,
    ) -> int:
        outage_undo = undo_of is not None and authz.unavailable and not authz.permitted
        if not authz.permitted and not outage_undo:
            log.warning(
                "kei denied %s for flag %s: %s (span %s)",
                action.kind.value,
                action.flag_id,
                authz.reason,
                authz.span_id,
            )
            return self.log.record(action, "denied", now, authz, undo_of=undo_of, actor_id=actor)
        if outage_undo:
            authz = replace(authz, reason=f"without_permit:{authz.reason}")
        # The row before the Discord call: a crash in between must not look like
        # "never tried". The result updates this same row; it never gets a second.
        action_id = self.log.start(action, now, authz, undo_of=undo_of, actor_id=actor)
        reply_id: int | None = None
        try:
            reply_id = await self._call_discord(action, now)
        except Exception as err:  # a Discord error is logged, never retried automatically
            log.error("discord %s for flag %s failed: %s", action.kind.value, action.flag_id, err)
            return self.log.finish(action_id, "failed", undo_of=undo_of)
        log.info(
            "done %s for flag %s (kei span %s)", action.kind.value, action.flag_id, authz.span_id
        )
        return self.log.finish(action_id, "done", reply_id=reply_id, undo_of=undo_of)

    async def _call_discord(self, action: PlannedAction, now: datetime) -> int | None:
        reason = f"clef-moderator flag {action.flag_id}: {action.reason}"
        match action.kind:
            case ActionKind.TIMEOUT:
                until = now + timedelta(seconds=action.duration_s)
                await self._discord.set_timeout(action.guild_id, action.user_id, until, reason)
                return None
            case ActionKind.CLEAR_TIMEOUT:
                await self._discord.set_timeout(action.guild_id, action.user_id, None, reason)
                return None
            case ActionKind.WARN:
                text = WARNING_TEMPLATE.format(
                    user_id=action.user_id,
                    category=action.category.replace("_", " "),
                    rules_url=self._rules_url,
                )
                return await self._discord.warning_reply(
                    action.channel_id, action.message_id, action.user_id, text
                )
            case ActionKind.RETRACT_WARNING:
                text = RETRACTION_TEMPLATE.format(user_id=action.user_id)
                return await self._discord.warning_reply(
                    action.channel_id, action.message_id, action.user_id, text
                )
        raise ActionRefusedError(f"no Discord call for {action.kind.value}")

    def _get(self, action_id: int) -> LoggedAction:
        found = self.log.get(action_id)
        assert found is not None
        return found

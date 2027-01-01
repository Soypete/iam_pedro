"""Scores in, at most one action out. Pure code, no I/O.

The gate order is the safety argument, so it is spelled out:

1. a self-harm card (``Route.OWNER_PING``) or any self-harm flag: no action, ever;
2. a phrase-check card (self-harm or threat; not scored by Clef): no action;
3. only flags in the ``likely`` band count; "needs a human look" is a card only;
4. only categories the action policy lists; everything else is a card only;
5. a flag scored too long after the message was posted: card only (stale);
6. of what is left, the strongest step wins (timeout over warn, longer over shorter).
"""

from __future__ import annotations

from collections.abc import Callable
from datetime import datetime

from ..policy import SELF_HARM, Band, Route
from ..review.cards import PHRASE_SOURCE, THREAT_SOURCE
from ..review.model import StoredFlag
from .model import ActionKind, PlannedAction
from .policy import ActionPolicy, Step

PriorLikely = Callable[[int, str, int, int, datetime], int]
"""(user_id, category, within_s, before_flag_id, now) -> that user's earlier "likely"
flags in that category within the window (not counting this flag)."""


def _strength(step: Step) -> tuple[int, int]:
    return (1 if step.kind is ActionKind.TIMEOUT else 0, step.duration_s)


def plan_action(
    flag: StoredFlag, policy: ActionPolicy, prior_likely: PriorLikely, now: datetime
) -> PlannedAction | None:
    if flag.route is not Route.REVIEW:
        return None
    if any(f.category == SELF_HARM for f in flag.flags):
        return None
    if flag.source in (PHRASE_SOURCE, THREAT_SOURCE):
        return None
    if (now - flag.posted_at).total_seconds() > policy.max_action_latency_s:
        return None
    best: tuple[Step, str, str] | None = None
    for f in flag.flags:
        if f.band is not Band.LIKELY:
            continue
        rules = policy.categories.get(f.category)
        if rules is None:
            continue
        step, why = rules.likely, f"{f.category} likely ({f.value:.2f})"
        if rules.repeat is not None:
            earlier = prior_likely(
                flag.author_id, f.category, rules.repeat.within_s, flag.flag_id, now
            )
            if earlier >= 1:
                step = rules.repeat.step
                why += f"; {earlier} earlier within {rules.repeat.within_s // 3600} h"
        if best is None or _strength(step) > _strength(best[0]):
            best = (step, f.category, why)
    if best is None:
        return None
    step, category, why = best
    return PlannedAction(
        kind=step.kind,
        category=category,
        flag_id=flag.flag_id,
        guild_id=flag.guild_id,
        channel_id=flag.channel_id,
        message_id=flag.message_id,
        user_id=flag.author_id,
        duration_s=step.duration_s,
        reason=why,
    )

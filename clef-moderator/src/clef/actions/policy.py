"""``policy/actions.v1.json``: which "likely" flags may lead to which action.

The file can only choose among ``AUTOMATIC_ACTIONS`` and only under the hard cap.
It can't name self-harm, and it can't make "needs a human look" act: the planner
reads only the ``likely`` band.
"""

from __future__ import annotations

import json
from collections.abc import Mapping
from dataclasses import dataclass
from pathlib import Path

from ..policy import NOUL_CATEGORIES, SELF_HARM
from .model import AUTOMATIC_ACTIONS, ActionKind, ActionRefusedError, check_limits

SUPPORTED_VERSION = 1


class ActionPolicyError(ValueError):
    """An action policy file the bot refuses to start with."""


@dataclass(frozen=True)
class Step:
    kind: ActionKind
    duration_s: int = 0


@dataclass(frozen=True)
class Repeat:
    within_s: int
    step: Step


@dataclass(frozen=True)
class CategoryActions:
    likely: Step
    repeat: Repeat | None = None


@dataclass(frozen=True)
class ActionPolicy:
    categories: Mapping[str, CategoryActions]
    max_action_latency_s: int = 900
    warn_min_interval_s: int = 600


def _int(value: object, where: str, minimum: int = 0) -> int:
    if isinstance(value, bool) or not isinstance(value, int) or value < minimum:
        raise ActionPolicyError(f"{where}: expected a whole number, {minimum} or more")
    return value


def _step(raw: object, where: str) -> Step:
    if not isinstance(raw, dict) or not set(raw) <= {"action", "duration_s"}:
        raise ActionPolicyError(f"{where}: expected {{action, duration_s?}}")
    try:
        kind = ActionKind(raw.get("action"))
    except ValueError:
        raise ActionPolicyError(f"{where}.action: unknown action {raw.get('action')!r}") from None
    if kind not in AUTOMATIC_ACTIONS:
        raise ActionPolicyError(f"{where}.action: {kind.value} can't be automatic")
    duration = _int(raw.get("duration_s", 0), f"{where}.duration_s")
    try:
        check_limits(kind, duration)
    except ActionRefusedError as err:
        raise ActionPolicyError(f"{where}: {err}") from None
    return Step(kind, duration)


def parse_action_policy(doc: object) -> ActionPolicy:
    if not isinstance(doc, dict):
        raise ActionPolicyError("action policy: expected an object")
    if doc.get("version") != SUPPORTED_VERSION:
        raise ActionPolicyError(f"action policy: expected version {SUPPORTED_VERSION}")
    allowed = {"version", "_note", "categories", "max_action_latency_s", "warn_min_interval_s"}
    extra = set(doc) - allowed
    if extra:
        raise ActionPolicyError(f"action policy: unknown field(s) {sorted(extra)}")
    raw_categories = doc.get("categories")
    if not isinstance(raw_categories, dict):
        raise ActionPolicyError("categories: expected an object")
    categories: dict[str, CategoryActions] = {}
    for name, raw in raw_categories.items():
        where = f"categories.{name}"
        if name == SELF_HARM:
            raise ActionPolicyError(f"{where}: self-harm is never actioned")
        if name not in NOUL_CATEGORIES:
            raise ActionPolicyError(f"{where}: not a scored category with a 'likely' band")
        if not isinstance(raw, dict) or "likely" not in raw or not set(raw) <= {"likely", "repeat"}:
            raise ActionPolicyError(f"{where}: expected {{likely, repeat?}}")
        repeat = None
        if "repeat" in raw:
            rep = raw["repeat"]
            if not isinstance(rep, dict) or "within_s" not in rep:
                raise ActionPolicyError(f"{where}.repeat: expected {{within_s, action, ...}}")
            step_raw = {k: v for k, v in rep.items() if k != "within_s"}
            repeat = Repeat(
                _int(rep["within_s"], f"{where}.repeat.within_s", 60),
                _step(step_raw, f"{where}.repeat"),
            )
        categories[name] = CategoryActions(_step(raw["likely"], f"{where}.likely"), repeat)
    return ActionPolicy(
        categories=categories,
        max_action_latency_s=_int(doc.get("max_action_latency_s", 900), "max_action_latency_s", 60),
        warn_min_interval_s=_int(doc.get("warn_min_interval_s", 600), "warn_min_interval_s"),
    )


def load_action_policy(path: Path) -> ActionPolicy:
    try:
        doc = json.loads(path.read_text(encoding="utf-8"))
    except ValueError:
        raise ActionPolicyError(f"{path.name}: not JSON") from None
    return parse_action_policy(doc)

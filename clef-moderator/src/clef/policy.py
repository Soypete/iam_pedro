"""Turn Clef's scores into a routing decision, with plain, testable rules.

Clef returns numbers. This module decides what a moderator sees. It can do only
three things (see ``Route``): log the scores, post a flag to the review channel,
or post it and ping the owner. It has no way to express a moderation action.
"""

from __future__ import annotations

import json
import math
from collections.abc import Mapping
from dataclasses import dataclass
from enum import Enum
from pathlib import Path

from .client import (
    ChoiceAnswer,
    ChoiceQuestion,
    ClefResponse,
    NoulAnswer,
    NoulQuestion,
    Question,
    ScoreAnswer,
    ScoreQuestion,
)

NOUL_CATEGORIES = ("spam", "scam", "harassment", "hate", "nsfw", "self_harm")
CATEGORIES = (*NOUL_CATEGORIES, "off_topic")
"""Labels a message in the synthetic set may carry."""

SELF_HARM = "self_harm"
HARASSMENT = "harassment"
SUPPORTED_POLICY_VERSIONS = (2, 3)
SELF_HARM_MAX_NEEDS_HUMAN = 0.30
"""A policy file may lower the self-harm cut, never raise it above this (chapter 7)."""

SELF_HARM_RESOURCES = (
    "US: call or text 988 (988 Suicide & Crisis Lifeline), https://988lifeline.org/",
    "US: text DISCORD to 741741 (Crisis Text Line)",
    "Other countries: https://findahelpline.com/",
)
"""Shown to the moderator on a self-harm flag. The bot never sends these to the member."""


class PolicyError(ValueError):
    """A policy file, or a response, that the policy can't use."""


class Route(Enum):
    LOG_ONLY = "log_only"
    """Not flagged: keep ids and scores only."""
    REVIEW = "review"
    """Post a flag card to the private review channel."""
    OWNER_PING = "owner_ping"
    """Post a self-harm card at the top of the queue and ping the owner."""


class Band(Enum):
    LIKELY = "likely"
    NEEDS_HUMAN = "needs_human"


@dataclass(frozen=True)
class Flag:
    category: str
    """A category, "off_topic", or "severity"."""
    band: Band
    value: float
    """The probability, or for severity the expected level."""


@dataclass(frozen=True)
class Decision:
    route: Route
    flags: tuple[Flag, ...]
    """Most urgent first: self-harm, then "likely", then "needs a human look"."""
    resources: tuple[str, ...]
    """Self-harm resources for the moderator; empty unless self-harm is flagged."""


@dataclass(frozen=True)
class CategoryRule:
    question: str
    likely: float
    needs_human: float


@dataclass(frozen=True)
class OffTopicRule:
    question: str
    option: str
    needs_human: float


@dataclass(frozen=True)
class SeverityRule:
    question: str
    needs_human: float
    """An expected level at or above this needs a human look."""


@dataclass(frozen=True)
class Policy:
    categories: Mapping[str, CategoryRule]
    off_topic: OffTopicRule
    severity: SeverityRule

    def check_against(self, questions: Mapping[str, Question]) -> None:
        """Refuse a policy that names a question the question file doesn't ask."""
        for name, rule in self.categories.items():
            if not isinstance(questions.get(rule.question), NoulQuestion):
                raise PolicyError(f"{name}: needs a noul question {rule.question!r}")
        topic = questions.get(self.off_topic.question)
        if not isinstance(topic, ChoiceQuestion) or self.off_topic.option not in topic.criteria:
            raise PolicyError(
                f"off_topic: needs a choice question {self.off_topic.question!r} "
                f"with option {self.off_topic.option!r}"
            )
        severity = questions.get(self.severity.question)
        if not isinstance(severity, ScoreQuestion):
            raise PolicyError(f"severity: needs a score question {self.severity.question!r}")
        if not 0 <= self.severity.needs_human <= len(severity.criteria) - 1:
            raise PolicyError("severity: needs_human is outside the question's levels")


# --- Loading -------------------------------------------------------------------


def _unit(value: object, where: str) -> float:
    if isinstance(value, bool) or not isinstance(value, int | float):
        raise PolicyError(f"{where}: expected a number")
    number = float(value)
    if not math.isfinite(number) or not 0.0 <= number <= 1.0:
        raise PolicyError(f"{where}: must be between 0 and 1")
    return number


def _exact(raw: object, fields: set[str], where: str) -> dict[str, object]:
    if not isinstance(raw, dict):
        raise PolicyError(f"{where}: expected an object")
    extra, missing = set(raw) - fields, fields - set(raw)
    if extra:
        raise PolicyError(f"{where}: unknown field(s) {sorted(extra)}")
    if missing:
        raise PolicyError(f"{where}: missing {sorted(missing)}")
    if not isinstance(raw.get("question"), str):
        raise PolicyError(f"{where}: question must be a question id")
    return raw


def load_policy(path: Path) -> Policy:
    doc = json.loads(path.read_text(encoding="utf-8"))
    version = doc.get("version") if isinstance(doc, dict) else None
    if isinstance(version, bool) or version not in SUPPORTED_POLICY_VERSIONS:
        raise PolicyError(f"{path.name}: expected policy version 2 or 3")
    top = {"version", "categories", "off_topic", "severity"}
    # Version 3 (chapter 6) has the same rules plus a record of how they were chosen.
    optional = {"_note"} | ({"tuning"} if version == 3 else set())
    extra = set(doc) - top - optional
    if extra:
        raise PolicyError(f"{path.name}: unknown field(s) {sorted(extra)}")
    if top - set(doc):
        raise PolicyError(f"{path.name}: missing {sorted(top - set(doc))}")
    raw_categories = doc["categories"]
    if not isinstance(raw_categories, dict):
        raise PolicyError("categories: expected an object")
    unknown = set(raw_categories) - set(NOUL_CATEGORIES)
    if unknown:
        raise PolicyError(f"unknown category {sorted(unknown)}")
    missing = set(NOUL_CATEGORIES) - set(raw_categories)
    if missing:
        raise PolicyError(f"categories: missing {sorted(missing)}")
    categories: dict[str, CategoryRule] = {}
    for name in NOUL_CATEGORIES:  # fixed order: it is also the tie-break order
        raw = _exact(raw_categories[name], {"question", "likely", "needs_human"}, name)
        likely = _unit(raw["likely"], f"{name}.likely")
        needs_human = _unit(raw["needs_human"], f"{name}.needs_human")
        if needs_human > likely:
            raise PolicyError(f"{name}: needs_human must not be above likely")
        categories[name] = CategoryRule(str(raw["question"]), likely, needs_human)
    if categories[SELF_HARM].needs_human > SELF_HARM_MAX_NEEDS_HUMAN:
        raise PolicyError(
            f"self_harm: needs_human must be {SELF_HARM_MAX_NEEDS_HUMAN} or lower; "
            "a missed self-harm message costs far more than a false flag"
        )
    off = _exact(doc["off_topic"], {"question", "option", "needs_human"}, "off_topic")
    if not isinstance(off["option"], str):
        raise PolicyError("off_topic.option must be an option id")
    sev = _exact(doc["severity"], {"question", "needs_human"}, "severity")
    level = sev["needs_human"]
    if isinstance(level, bool) or not isinstance(level, int | float) or level < 0:
        raise PolicyError("severity.needs_human must be a level, 0 or more")
    return Policy(
        categories=categories,
        off_topic=OffTopicRule(
            str(off["question"]), off["option"], _unit(off["needs_human"], "off_topic")
        ),
        severity=SeverityRule(str(sev["question"]), float(level)),
    )


# --- Deciding ------------------------------------------------------------------


def _band(p: float, likely: float, needs_human: float) -> Band | None:
    if p >= likely:
        return Band.LIKELY
    if p >= needs_human:
        return Band.NEEDS_HUMAN
    return None


def decide(response: ClefResponse, policy: Policy) -> Decision:
    """Route one scored message. Questions the response lacks are skipped."""
    answers = response.answers
    flags: list[Flag] = []
    for name, rule in policy.categories.items():
        answer = answers.get(rule.question)
        if answer is None:
            continue
        if not isinstance(answer, NoulAnswer):
            raise PolicyError(f"{name}: expected a noul answer for {rule.question!r}")
        band = _band(answer.p_true, rule.likely, rule.needs_human)
        if band is not None:
            flags.append(Flag(name, band, answer.p_true))

    topic = answers.get(policy.off_topic.question)
    if isinstance(topic, ChoiceAnswer):
        p_off = topic.probabilities.get(policy.off_topic.option, 0.0)
        if topic.choice == policy.off_topic.option and p_off >= policy.off_topic.needs_human:
            flags.append(Flag("off_topic", Band.NEEDS_HUMAN, p_off))

    severity = answers.get(policy.severity.question)
    if isinstance(severity, ScoreAnswer) and severity.score >= policy.severity.needs_human:
        flags.append(Flag("severity", Band.NEEDS_HUMAN, severity.score))

    # Stable sort: self-harm first, then likely before needs-a-human; ties keep
    # the policy's category order.
    flags.sort(key=lambda f: (f.category != SELF_HARM, f.band is not Band.LIKELY))
    self_harm = any(f.category == SELF_HARM for f in flags)
    if self_harm:
        route = Route.OWNER_PING
    elif flags:
        route = Route.REVIEW
    else:
        route = Route.LOG_ONLY
    return Decision(
        route=route,
        flags=tuple(flags),
        resources=SELF_HARM_RESOURCES if self_harm else (),
    )


def policy_doc(policy: Policy, *, version: int = 3, **extra: object) -> dict[str, object]:
    """The JSON shape ``load_policy`` reads, for writing a tuned policy file."""
    return {
        "version": version,
        **extra,
        "categories": {
            name: {"question": r.question, "likely": r.likely, "needs_human": r.needs_human}
            for name, r in policy.categories.items()
        },
        "off_topic": {
            "question": policy.off_topic.question,
            "option": policy.off_topic.option,
            "needs_human": policy.off_topic.needs_human,
        },
        "severity": {
            "question": policy.severity.question,
            "needs_human": policy.severity.needs_human,
        },
    }

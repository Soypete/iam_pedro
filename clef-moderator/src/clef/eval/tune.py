"""Choose flag thresholds from the tune split, cautiously.

The rule, per category (the "needs a human" cut only; "likely" just changes a
label and is left alone unless it would end up below the cut):

1. Fewer than ``MIN_POSITIVES`` labelled examples in the tune split: keep the
   starting value. There is nothing to learn from one message.
2. Recall at the starting value already meets the target: keep it.
3. Otherwise lower it to the highest grid value that meets the target recall,
   but not below the category's floor, and only if precision on the tune split
   stays at or above ``min_precision``. If that fails, keep the starting value.

Thresholds are never raised: a flag a human dismisses is cheap; a miss is not.
"""

from __future__ import annotations

from collections.abc import Sequence
from dataclasses import dataclass, replace

from ..policy import NOUL_CATEGORIES, CategoryRule, Policy
from .metrics import GRID, evaluate
from .results import ResultRow
from .split import Split

MIN_POSITIVES = 2
MIN_PRECISION = 0.5
TARGET_RECALL = {name: 0.75 for name in NOUL_CATEGORIES} | {"self_harm": 0.95}
FLOORS = {name: 0.20 for name in NOUL_CATEGORIES} | {"self_harm": 0.10}


@dataclass(frozen=True)
class Change:
    category: str
    before: float
    after: float
    reason: str


def _tune_one(
    name: str, rule: CategoryRule, rows: Sequence[ResultRow], policy: Policy, min_precision: float
) -> tuple[CategoryRule, Change]:
    start = rule.needs_human
    counts = evaluate(rows, name, start, policy)
    keep = rule, Change(name, start, start, "")
    if counts.positives < MIN_POSITIVES:
        reason = f"kept: fewer than {MIN_POSITIVES} labelled examples in the tune split"
        return rule, replace(keep[1], reason=reason)
    target = TARGET_RECALL[name]
    if (counts.recall or 0.0) >= target:
        return rule, replace(keep[1], reason=f"kept: recall already {counts.recall:.2f}")
    for threshold in sorted((t for t in GRID if t < start), reverse=True):
        lower = evaluate(rows, name, threshold, policy)
        if (lower.recall or 0.0) < target:
            continue
        if threshold < FLOORS[name]:
            break
        if (lower.precision or 0.0) < min_precision:
            reason = (
                f"kept: reaching recall {target} needs {threshold:.2f}, "
                f"with too many false alarms (precision {lower.precision or 0.0:.2f})"
            )
            return rule, replace(keep[1], reason=reason)
        tuned = replace(rule, needs_human=threshold, likely=max(rule.likely, threshold))
        reason = (
            f"lowered: recall {counts.recall or 0.0:.2f} -> {lower.recall:.2f}, "
            f"precision {lower.precision:.2f} on the tune split"
        )
        return tuned, Change(name, start, threshold, reason)
    return rule, replace(keep[1], reason=f"kept: no threshold above the floor reaches {target}")


def tune_policy(
    start: Policy, tune_rows: Sequence[ResultRow], *, min_precision: float = MIN_PRECISION
) -> tuple[Policy, list[Change]]:
    """Tune on ``tune_rows`` only. The caller picks the rows; see ``tune_from_split``."""
    categories: dict[str, CategoryRule] = {}
    changes: list[Change] = []
    for name, rule in start.categories.items():
        categories[name], change = _tune_one(name, rule, tune_rows, start, min_precision)
        changes.append(change)
    return replace(start, categories=categories), changes


def tune_from_split(
    start: Policy, rows: Sequence[ResultRow], split: Split
) -> tuple[Policy, list[Change]]:
    return tune_policy(start, [r for r in rows if split.side_of(r.id) == "tune"])

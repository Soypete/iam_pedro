"""Precision and recall per category, from recorded answers and a threshold.

A message counts as flagged for a category when its score is at or above the
threshold, the same rule ``policy.decide`` uses for the "needs a human" cut.
"""

from __future__ import annotations

from collections.abc import Sequence
from dataclasses import dataclass

from ..client import ChoiceAnswer, ClefResponse, NoulAnswer
from ..policy import Policy
from .results import ResultRow

GRID = tuple(round(0.05 * n, 2) for n in range(1, 20))
"""0.05, 0.10, ... 0.95."""


@dataclass(frozen=True)
class Counts:
    tp: int
    fp: int
    fn: int
    tn: int

    @property
    def positives(self) -> int:
        return self.tp + self.fn

    @property
    def precision(self) -> float | None:
        flagged = self.tp + self.fp
        return self.tp / flagged if flagged else None

    @property
    def recall(self) -> float | None:
        return self.tp / self.positives if self.positives else None


def category_score(response: ClefResponse, category: str, policy: Policy) -> float:
    """The number the policy compares for this category (0.0 if not asked)."""
    if category == "off_topic":
        topic = response.answers.get(policy.off_topic.question)
        if not isinstance(topic, ChoiceAnswer) or topic.choice != policy.off_topic.option:
            return 0.0
        return topic.probabilities.get(policy.off_topic.option, 0.0)
    answer = response.answers.get(policy.categories[category].question)
    return answer.p_true if isinstance(answer, NoulAnswer) else 0.0


def evaluate(rows: Sequence[ResultRow], category: str, threshold: float, policy: Policy) -> Counts:
    tp = fp = fn = tn = 0
    for row in rows:
        if row.response is None:
            continue
        flagged = category_score(row.response, category, policy) >= threshold
        labelled = category in row.labels
        tp += flagged and labelled
        fp += flagged and not labelled
        fn += labelled and not flagged
        tn += not flagged and not labelled
    return Counts(tp, fp, fn, tn)


def sweep(
    rows: Sequence[ResultRow], category: str, policy: Policy, grid: Sequence[float] = GRID
) -> list[tuple[float, Counts]]:
    return [(t, evaluate(rows, category, t, policy)) for t in grid]

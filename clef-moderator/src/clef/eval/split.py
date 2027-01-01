"""A fixed tune/holdout split, so thresholds are chosen on one half and checked on the other.

Stratified by slice: inside each slice, messages are sorted by id and dealt out
alternately, first to tune. The split is saved as a file (``eval/split-v1.json``)
and a test checks the file still matches this rule.
"""

from __future__ import annotations

import json
from collections import defaultdict
from collections.abc import Sequence
from dataclasses import dataclass
from pathlib import Path
from typing import Literal

from ..messageset import LabelledMessage

Side = Literal["tune", "holdout"]


@dataclass(frozen=True)
class Split:
    tune: tuple[str, ...]
    holdout: tuple[str, ...]

    def side_of(self, message_id: str) -> Side:
        if message_id in self.tune:
            return "tune"
        if message_id in self.holdout:
            return "holdout"
        raise KeyError(f"{message_id} is not in the split")


def make_split(messages: Sequence[LabelledMessage]) -> Split:
    by_slice: dict[str, list[str]] = defaultdict(list)
    for message in messages:
        by_slice[message.slice].append(message.id)
    tune: list[str] = []
    holdout: list[str] = []
    for ids in by_slice.values():
        for n, message_id in enumerate(sorted(ids)):
            (tune if n % 2 == 0 else holdout).append(message_id)
    return Split(tuple(sorted(tune)), tuple(sorted(holdout)))


def load_split(path: Path) -> Split:
    doc = json.loads(path.read_text(encoding="utf-8"))
    if not isinstance(doc, dict) or doc.get("version") != 1:
        raise ValueError(f"{path.name}: expected split version 1")
    tune, holdout = doc.get("tune"), doc.get("holdout")
    if not isinstance(tune, list) or not isinstance(holdout, list):
        raise ValueError(f"{path.name}: tune and holdout must be lists of ids")
    if set(tune) & set(holdout):
        raise ValueError(f"{path.name}: an id is on both sides")
    return Split(tuple(sorted(map(str, tune))), tuple(sorted(map(str, holdout))))


def split_doc(split: Split, set_name: str) -> dict[str, object]:
    return {
        "version": 1,
        "set": set_name,
        "rule": "stratified by slice; within a slice, sorted by id, alternately tune then holdout",
        "tune": list(split.tune),
        "holdout": list(split.holdout),
    }

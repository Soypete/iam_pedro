"""Read a results file written by ``clef-score-set`` back into typed answers.

The file holds ids, labels and Clef's parsed answers, never message text. Each
answer is rebuilt into the wire shape and checked again by ``parse_response``,
so a hand-edited results file can't slip a bad number past the policy.
"""

from __future__ import annotations

import json
from collections.abc import Mapping
from dataclasses import dataclass
from pathlib import Path
from typing import Any

from ..client import ClefResponse, ResponseError, parse_response


class ResultsError(ValueError):
    """A results file we can't read."""


@dataclass(frozen=True)
class ResultRow:
    id: str
    slice: str
    labels: tuple[str, ...]
    response: ClefResponse | None
    """None when scoring that message failed."""


def to_wire(answer: Mapping[str, Any]) -> dict[str, Any]:
    """Turn a parsed answer (as saved with ``asdict``) back into Clef's wire shape."""
    if "p_true" in answer:
        return {"type": "noul", "noul": answer["p_true"]}
    if "choice" in answer:
        return {"type": "choice", **answer}
    if "score" in answer:
        return {"type": "score", **answer}
    raise ResultsError(f"unknown answer shape {sorted(answer)}")


def response_from_answers(answers: Mapping[str, Mapping[str, Any]]) -> ClefResponse:
    body = {"model": "clef", "answers": {q: to_wire(a) for q, a in answers.items()}}
    return parse_response(body)


def load_results(path: Path) -> list[ResultRow]:
    rows: list[ResultRow] = []
    for number, line in enumerate(path.read_text(encoding="utf-8").splitlines(), start=1):
        if not line.strip():
            continue
        try:
            raw = json.loads(line)
        except ValueError:
            raise ResultsError(f"line {number}: not JSON") from None
        if raw.get("kind") != "result":
            continue
        try:
            response = response_from_answers(raw["answers"]) if "answers" in raw else None
            rows.append(
                ResultRow(str(raw["id"]), str(raw["slice"]), tuple(raw["labels"]), response)
            )
        except (KeyError, TypeError, ResponseError) as err:
            raise ResultsError(f"line {number}: {err}") from err
    if not rows:
        raise ResultsError(f"{path.name}: no results")
    return rows

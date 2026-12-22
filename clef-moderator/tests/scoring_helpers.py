"""Chapter 5 test doubles: a Clef that replays real recorded answers, and a model list.

``RecordedClef`` answers each synthetic message with what the real Clef answered
for it in chapter 2's v2 run (fixtures/results/v2.jsonl). ``FakeModels`` returns a
``/v1/models`` body in the real router shape (fixtures/models/router.json); the
statuses in each test are chosen for that test.
"""

from __future__ import annotations

import json
from collections.abc import Mapping
from dataclasses import dataclass, field
from datetime import UTC, datetime, timedelta
from typing import Any

from clef.client import ClefResponse, Question, parse_response
from clef.messageset import LabelledMessage, load_message_set
from clef.state import format_state

from .helpers import MESSAGE_SET, RESULTS_V2

T0 = datetime(2026, 11, 23, 12, 0, 0, tzinfo=UTC)


def _wire(answer: Mapping[str, Any]) -> dict[str, Any]:
    if "p_true" in answer:
        return {"type": "noul", "noul": answer["p_true"]}
    if "choice" in answer:
        return {"type": "choice", **answer}
    return {"type": "score", **answer}


def recorded_answers() -> dict[str, dict[str, Any]]:
    """Set id -> a /v1/systemone response body rebuilt from the recorded run."""
    bodies = {}
    for line in RESULTS_V2.read_text(encoding="utf-8").splitlines():
        row = json.loads(line)
        if row.get("kind") == "result" and "answers" in row:
            answers = {qid: _wire(a) for qid, a in row["answers"].items()}
            bodies[row["id"]] = {"model": "clef", "answers": answers, "usage": {}}
    return bodies


def synthetic() -> dict[str, LabelledMessage]:
    return {m.id: m for m in load_message_set(MESSAGE_SET)}


@dataclass
class RecordedClef:
    """Looks the state up by its message text. Unknown text is an error."""

    fail_next: int = 0
    warm_ups: int = 0
    calls: list[str] = field(default_factory=list)
    on_call: Any = None

    def __post_init__(self) -> None:
        self._bodies = recorded_answers()
        self._by_text = {m.text: sid for sid, m in synthetic().items()}

    def ask(self, state: str, questions: Mapping[str, Question]) -> ClefResponse:
        if self.on_call is not None:
            self.on_call()
        message = state.split("\nMessage: ", 1)[1]
        set_id = next(
            sid for text, sid in self._by_text.items() if format_state(text, "x").endswith(message)
        )
        self.calls.append(set_id)
        if self.fail_next > 0:
            self.fail_next -= 1
            raise OSError("connection refused (fake)")
        return parse_response(self._bodies[set_id], expected=set(questions))

    def ask_retrying(
        self,
        state: str,
        questions: Mapping[str, Question],
        policy: object = None,
        *,
        ready: object = None,
    ) -> tuple[ClefResponse, int]:
        """No retries in process: a failure here is a real failure (see test_scorer_swap.py)."""
        return self.ask(state, questions), 1

    def warm_up(self, deadline_s: float = 180.0, poll_s: float = 5.0) -> float:
        self.warm_ups += 1
        return 0.0


def models_body(**status: str) -> dict[str, Any]:
    """{"data": [{"id": ..., "status": {"value": ...}}]}, the real router shape."""
    return {
        "object": "list",
        "data": [
            {"id": mid, "object": "model", "status": {"value": value}}
            for mid, value in status.items()
        ],
    }


@dataclass
class FakeModels:
    body: Any = field(default_factory=lambda: models_body(clef="unloaded", qwen="unloaded"))
    calls: int = 0

    def list_models(self) -> object:
        self.calls += 1
        return self.body


def days(n: float) -> timedelta:
    return timedelta(days=n)

"""A small typed client for Clef's ``POST /v1/systemone``.

Clef does not write text. You send a ``state`` (the text to judge) and a set of
questions; it returns a probability for each question and option.

Facts this module is built on (verified against llama-server on 2026-11-23):

- Every question needs ``instructions``. Without them the server answers 400
  ``questions.<id>: "instructions" must be provided``.
- ``noul`` is the yes/no type. Its answer is ``{"type": "noul", "noul": p_true}``.
- ``choice`` takes ``criteria`` as an object (option id -> description). Its answer
  carries ``choice``, ``probabilities`` and ``confidence``.
- ``score`` takes ``criteria`` as an array of levels. Its answer carries ``score``
  (the expected level), ``legend``, ``probabilities`` and ``confidence``.

The response is model output from a network peer, so it is checked field by field
here before anything else in the project uses it.
"""

from __future__ import annotations

import json
import math
from collections.abc import Mapping
from dataclasses import dataclass
from pathlib import Path
from typing import Any

MODEL = "clef"
# v1 and v2 share one file shape; v2 has more questions and new wording.
SUPPORTED_QUESTION_VERSIONS = (1, 2)


class QuestionError(ValueError):
    """A question or request we refuse to send."""


class ResponseError(ValueError):
    """A response from Clef that does not have the shape we expect."""


# --- Questions -----------------------------------------------------------------


def _check_instructions(instructions: object, where: str) -> None:
    if not isinstance(instructions, str) or not instructions.strip():
        raise QuestionError(f'{where}: "instructions" must be a non-empty string')


@dataclass(frozen=True)
class NoulQuestion:
    """A yes/no question. Clef answers with the probability of yes."""

    instructions: str

    def __post_init__(self) -> None:
        _check_instructions(self.instructions, "question")

    def to_wire(self) -> dict[str, Any]:
        return {"type": "noul", "instructions": self.instructions}


@dataclass(frozen=True)
class ChoiceQuestion:
    """Pick one option. ``criteria`` maps option id to a description."""

    instructions: str
    criteria: Mapping[str, str]

    def __post_init__(self) -> None:
        _check_instructions(self.instructions, "question")
        if len(self.criteria) < 2:
            raise QuestionError("choice criteria need at least 2 options")
        for key, text in self.criteria.items():
            if not key or not isinstance(text, str) or not text.strip():
                raise QuestionError(f"choice option {key!r} needs a non-empty description")

    def to_wire(self) -> dict[str, Any]:
        return {
            "type": "choice",
            "instructions": self.instructions,
            "criteria": dict(self.criteria),
        }


@dataclass(frozen=True)
class ScoreQuestion:
    """Place the state on a scale. ``criteria`` lists the levels, lowest first."""

    instructions: str
    criteria: tuple[str, ...]

    def __post_init__(self) -> None:
        _check_instructions(self.instructions, "question")
        if len(self.criteria) < 2:
            raise QuestionError("score criteria need at least 2 levels")
        if any(not isinstance(level, str) or not level.strip() for level in self.criteria):
            raise QuestionError("score levels must be non-empty strings")

    def to_wire(self) -> dict[str, Any]:
        return {
            "type": "score",
            "instructions": self.instructions,
            "criteria": list(self.criteria),
        }


Question = NoulQuestion | ChoiceQuestion | ScoreQuestion

_QUESTION_FIELDS = {
    "noul": {"type", "instructions"},
    "choice": {"type", "instructions", "criteria"},
    "score": {"type", "instructions", "criteria"},
}


def _parse_question(qid: str, raw: object) -> Question:
    if not isinstance(raw, Mapping):
        raise QuestionError(f"{qid}: a question must be an object")
    qtype = raw.get("type")
    if qtype not in _QUESTION_FIELDS:
        raise QuestionError(f"{qid}: unknown type {qtype!r} (use noul, choice or score)")
    extra = set(raw) - _QUESTION_FIELDS[qtype]
    if extra:
        raise QuestionError(f"{qid}: unknown field(s) {sorted(extra)}")
    _check_instructions(raw.get("instructions"), qid)
    instructions = raw["instructions"]
    try:
        if qtype == "noul":
            return NoulQuestion(instructions=instructions)
        criteria = raw.get("criteria")
        if qtype == "choice":
            if not isinstance(criteria, Mapping):
                raise QuestionError(f"{qid}: choice criteria must be an object of id -> text")
            return ChoiceQuestion(instructions=instructions, criteria=dict(criteria))
        if not isinstance(criteria, list):
            raise QuestionError(f"{qid}: score criteria must be an array of levels")
        return ScoreQuestion(instructions=instructions, criteria=tuple(criteria))
    except QuestionError as err:
        if str(err).startswith(f"{qid}:"):
            raise
        raise QuestionError(f"{qid}: {err}") from err


def parse_questions(raw: Mapping[str, object]) -> dict[str, Question]:
    """Turn a ``{id: {...}}`` mapping into typed questions, refusing bad ones."""
    if not raw:
        raise QuestionError("ask at least one question")
    return {qid: _parse_question(qid, spec) for qid, spec in raw.items()}


def load_questions(path: Path) -> dict[str, Question]:
    """Load a versioned question file such as ``questions/v2.json``."""
    doc = json.loads(path.read_text(encoding="utf-8"))
    version = doc.get("version") if isinstance(doc, dict) else None
    if isinstance(version, bool) or version not in SUPPORTED_QUESTION_VERSIONS:
        raise QuestionError(f"{path.name}: expected question file version 1 or 2")
    questions = doc.get("questions")
    if not isinstance(questions, dict):
        raise QuestionError(f"{path.name}: missing a questions object")
    return parse_questions(questions)


def build_request(
    state: str, questions: Mapping[str, Question], model: str = MODEL
) -> dict[str, Any]:
    """Build the JSON body for ``/v1/systemone``.

    Checks every question again, so a question built by hand cannot skip the rule
    that each one has instructions.
    """
    if not state.strip():
        raise QuestionError("state must be non-empty text")
    if not questions:
        raise QuestionError("ask at least one question")
    for qid, question in questions.items():
        _check_instructions(question.instructions, qid)
    return {
        "model": model,
        "state": state,
        "questions": {qid: q.to_wire() for qid, q in questions.items()},
    }


# --- Answers -------------------------------------------------------------------


@dataclass(frozen=True)
class NoulAnswer:
    p_true: float


@dataclass(frozen=True)
class ChoiceAnswer:
    choice: str
    probabilities: dict[str, float]
    confidence: float


@dataclass(frozen=True)
class ScoreAnswer:
    score: float
    """The expected level: the sum of level x probability, so 2.2 sits between 2 and 3."""
    legend: dict[int, str]
    probabilities: dict[int, float]
    confidence: float

    @property
    def most_likely_level(self) -> int:
        return max(self.probabilities, key=lambda level: self.probabilities[level])

    @property
    def most_likely_label(self) -> str:
        return self.legend[self.most_likely_level]


Answer = NoulAnswer | ChoiceAnswer | ScoreAnswer


@dataclass(frozen=True)
class ClefResponse:
    model: str
    answers: dict[str, Answer]
    input_tokens: int | None


def _prob(value: object, where: str) -> float:
    if isinstance(value, bool) or not isinstance(value, int | float):
        raise ResponseError(f"{where}: expected a number, got {value!r}")
    number = float(value)
    if not math.isfinite(number) or not 0.0 <= number <= 1.0:
        raise ResponseError(f"{where}: probability must be between 0 and 1, got {number}")
    return number


def _str_map(value: object, where: str) -> dict[str, object]:
    if not isinstance(value, dict) or not value:
        raise ResponseError(f"{where}: expected a non-empty object")
    return {str(k): v for k, v in value.items()}


def _level(key: str, where: str) -> int:
    if not key.isdigit():
        raise ResponseError(f"{where}: level key {key!r} is not an integer")
    return int(key)


def _parse_answer(qid: str, raw: object) -> Answer:
    if not isinstance(raw, dict):
        raise ResponseError(f"{qid}: an answer must be an object")
    atype = raw.get("type")
    if atype == "noul":
        return NoulAnswer(p_true=_prob(raw.get("noul"), f"{qid}.noul"))
    if atype == "choice":
        probs = {
            k: _prob(v, f"{qid}.probabilities.{k}")
            for k, v in _str_map(raw.get("probabilities"), f"{qid}.probabilities").items()
        }
        choice = raw.get("choice")
        if not isinstance(choice, str) or choice not in probs:
            raise ResponseError(f"{qid}: choice {choice!r} is not among {sorted(probs)}")
        return ChoiceAnswer(
            choice=choice,
            probabilities=probs,
            confidence=_prob(raw.get("confidence"), f"{qid}.confidence"),
        )
    if atype == "score":
        probs_raw = _str_map(raw.get("probabilities"), f"{qid}.probabilities")
        legend_raw = _str_map(raw.get("legend"), f"{qid}.legend")
        probs_i = {
            _level(k, f"{qid}.probabilities"): _prob(v, f"{qid}.probabilities.{k}")
            for k, v in probs_raw.items()
        }
        legend: dict[int, str] = {}
        for k, v in legend_raw.items():
            if not isinstance(v, str):
                raise ResponseError(f"{qid}.legend.{k}: expected a label")
            legend[_level(k, f"{qid}.legend")] = v
        if set(legend) != set(probs_i):
            raise ResponseError(f"{qid}: legend levels and probability levels differ")
        score = raw.get("score")
        if isinstance(score, bool) or not isinstance(score, int | float):
            raise ResponseError(f"{qid}.score: expected a number, got {score!r}")
        if not min(legend) <= float(score) <= max(legend):
            raise ResponseError(f"{qid}.score: {score} is outside levels {sorted(legend)}")
        return ScoreAnswer(
            score=float(score),
            legend=legend,
            probabilities=probs_i,
            confidence=_prob(raw.get("confidence"), f"{qid}.confidence"),
        )
    raise ResponseError(f"{qid}: unknown answer type {atype!r}")


def parse_response(body: object, expected: set[str] | None = None) -> ClefResponse:
    """Parse and check a ``/v1/systemone`` response body.

    ``expected`` is the set of question ids you asked; any missing answer is an error.
    """
    if not isinstance(body, dict):
        raise ResponseError("response must be a JSON object")
    model = body.get("model")
    if not isinstance(model, str):
        raise ResponseError("response is missing model")
    raw_answers = body.get("answers")
    if not isinstance(raw_answers, dict):
        raise ResponseError("response is missing an answers object")
    if expected is not None:
        missing = sorted(expected - set(raw_answers))
        if missing:
            raise ResponseError(f"missing answer(s) for {missing}")
    usage = body.get("usage")
    tokens = usage.get("input_tokens") if isinstance(usage, dict) else None
    return ClefResponse(
        model=model,
        answers={qid: _parse_answer(qid, raw) for qid, raw in raw_answers.items()},
        input_tokens=tokens if isinstance(tokens, int) and not isinstance(tokens, bool) else None,
    )

"""Loading questions and building the request body."""

import json

import pytest

from clef.client import (
    ChoiceQuestion,
    NoulQuestion,
    QuestionError,
    ScoreQuestion,
    build_request,
    load_questions,
    parse_questions,
)

from .helpers import FIXTURES, QUESTIONS_V1, load_json, message


def test_v1_questions_load_with_their_types() -> None:
    questions = load_questions(QUESTIONS_V1)
    assert list(questions) == ["scam", "topic", "severity"]
    assert isinstance(questions["scam"], NoulQuestion)
    assert isinstance(questions["topic"], ChoiceQuestion)
    assert questions["topic"].criteria == {
        "on_topic": "about Go programming",
        "off_topic": "anything else",
    }
    assert isinstance(questions["severity"], ScoreQuestion)
    assert questions["severity"].criteria == ("none", "low", "medium", "high")


def test_question_without_instructions_is_refused() -> None:
    # The server answers 400 'questions.topic: "instructions" must be provided'.
    # We refuse before sending, and name the question.
    raw = {"topic": {"type": "choice", "criteria": {"a": "x", "b": "y"}}}
    with pytest.raises(QuestionError, match=r"topic.*instructions"):
        parse_questions(raw)


@pytest.mark.parametrize("instructions", ["", "   "])
def test_blank_instructions_are_refused(instructions: str) -> None:
    with pytest.raises(QuestionError, match="instructions"):
        NoulQuestion(instructions=instructions)


def test_build_request_refuses_a_hand_built_question_without_instructions() -> None:
    # A caller can skip parse_questions; build_request checks again.
    question = NoulQuestion.__new__(NoulQuestion)
    object.__setattr__(question, "instructions", "")
    with pytest.raises(QuestionError, match=r"scam.*instructions"):
        build_request("hello", {"scam": question})


@pytest.mark.parametrize(
    ("raw", "fragment"),
    [
        ({"x": {"type": "yesno", "instructions": "?"}}, "unknown type"),
        ({"x": {"type": "noul", "instructions": "?", "extra": 1}}, "unknown field"),
        ({"x": {"type": "choice", "instructions": "?", "criteria": {"a": "only one"}}}, "2"),
        ({"x": {"type": "choice", "instructions": "?", "criteria": ["a", "b"]}}, "object"),
        ({"x": {"type": "score", "instructions": "?", "criteria": ["one"]}}, "2"),
        ({"x": {"type": "score", "instructions": "?", "criteria": {"a": "b"}}}, "array"),
        ({}, "at least one"),
    ],
)
def test_malformed_questions_are_refused(raw: dict[str, object], fragment: str) -> None:
    with pytest.raises(QuestionError, match=fragment):
        parse_questions(raw)


def test_empty_state_is_refused() -> None:
    with pytest.raises(QuestionError, match="state"):
        build_request("  ", load_questions(QUESTIONS_V1))


def test_request_body_snapshot() -> None:
    body = build_request(message("nitro-scam"), load_questions(QUESTIONS_V1))
    expected = load_json(FIXTURES / "requests" / "nitro-scam.request.json")
    assert body == expected
    # Key order is part of the snapshot, so a diff on the wire is easy to read.
    assert json.dumps(body) == json.dumps(expected)

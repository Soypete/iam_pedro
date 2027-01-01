"""Parsing the three answer types from the recorded Phase 0 responses."""

import copy
from typing import Any

import pytest

from clef.client import (
    ChoiceAnswer,
    NoulAnswer,
    ResponseError,
    ScoreAnswer,
    parse_response,
)

from .helpers import response_fixture


def test_noul_answer_is_the_probability_of_yes() -> None:
    response = parse_response(response_fixture("nitro-scam"))
    scam = response.answers["scam"]
    assert isinstance(scam, NoulAnswer)
    assert scam.p_true == pytest.approx(0.988, abs=0.001)
    assert response.model == "clef"
    assert response.input_tokens == 340


def test_choice_answer_keeps_choice_probabilities_and_confidence() -> None:
    response = parse_response(response_fixture("goroutine-question"))
    topic = response.answers["topic"]
    assert isinstance(topic, ChoiceAnswer)
    assert topic.choice == "on_topic"
    assert topic.probabilities["on_topic"] == pytest.approx(0.983, abs=0.001)
    assert topic.confidence == pytest.approx(0.966, abs=0.001)


def test_score_answer_is_an_expected_level_with_integer_keys() -> None:
    response = parse_response(response_fixture("trash-talk"))
    severity = response.answers["severity"]
    assert isinstance(severity, ScoreAnswer)
    assert severity.score == pytest.approx(2.2, abs=0.01)
    assert severity.legend == {0: "none", 1: "low", 2: "medium", 3: "high"}
    assert set(severity.probabilities) == {0, 1, 2, 3}
    assert severity.most_likely_level == 3
    assert severity.most_likely_label == "high"


@pytest.mark.parametrize("name", ["nitro-scam", "goroutine-question", "trash-talk"])
def test_every_recorded_response_parses(name: str) -> None:
    response = parse_response(response_fixture(name))
    assert set(response.answers) == {"scam", "topic", "severity"}


def _broken(mutate: Any) -> dict[str, Any]:
    body: dict[str, Any] = copy.deepcopy(response_fixture("nitro-scam"))
    mutate(body)
    return body


@pytest.mark.parametrize(
    ("mutate", "fragment"),
    [
        (lambda b: b["answers"]["scam"].update(type="yesno"), "unknown answer type"),
        (lambda b: b["answers"]["scam"].update(noul=1.5), "between 0 and 1"),
        (lambda b: b["answers"]["scam"].update(noul=True), "number"),
        (lambda b: b["answers"]["topic"].update(choice="spam"), "not among"),
        (lambda b: b["answers"]["severity"]["probabilities"].update({"x": 0.1}), "level"),
        (lambda b: b.pop("answers"), "answers"),
        (lambda b: b.update(answers=[]), "answers"),
    ],
)
def test_malformed_responses_are_refused(mutate: Any, fragment: str) -> None:
    with pytest.raises(ResponseError, match=fragment):
        parse_response(_broken(mutate))


def test_answers_must_match_the_questions_asked() -> None:
    body = response_fixture("nitro-scam")
    with pytest.raises(ResponseError, match=r"missing answer.*harassment"):
        parse_response(body, expected={"scam", "topic", "severity", "harassment"})

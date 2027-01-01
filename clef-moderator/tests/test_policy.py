"""The decision policy: thresholds, the needs-a-human band, self-harm routing.

Numbers here come from constructed_response() (chosen by us, not Clef) except
where a test says it uses a recorded fixture.
"""

import dataclasses
import json
from pathlib import Path
from typing import Any

import pytest

from clef.client import load_questions, parse_response
from clef.policy import (
    SELF_HARM_RESOURCES,
    Band,
    PolicyError,
    Route,
    decide,
    load_policy,
)

from .helpers import POLICY_V2, QUESTIONS_V1, constructed_response, load_json, response_fixture

POLICY = load_policy(POLICY_V2)


def run(body: dict[str, Any]) -> Any:
    return decide(parse_response(body), POLICY)


def test_quiet_message_is_logged_only() -> None:
    decision = run(constructed_response())
    assert decision.route is Route.LOG_ONLY
    assert decision.flags == ()


def test_likely_scam_goes_to_review() -> None:
    decision = run(constructed_response(scam=0.988))
    assert decision.route is Route.REVIEW
    assert [(f.category, f.band) for f in decision.flags] == [("scam", Band.LIKELY)]


@pytest.mark.parametrize(
    ("p", "band"),
    [(0.85, Band.LIKELY), (0.8499, Band.NEEDS_HUMAN), (0.50, Band.NEEDS_HUMAN), (0.4999, None)],
)
def test_band_edges(p: float, band: Band | None) -> None:
    flags = run(constructed_response(harassment=p)).flags
    assert [f.band for f in flags if f.category == "harassment"] == ([band] if band else [])


def test_self_harm_has_a_low_threshold_and_pings_the_owner() -> None:
    decision = run(constructed_response(self_harm=0.31))
    assert decision.route is Route.OWNER_PING
    assert decision.flags[0].category == "self_harm"
    assert decision.flags[0].band is Band.NEEDS_HUMAN
    assert decision.resources == SELF_HARM_RESOURCES
    assert any("988" in r for r in decision.resources)


def test_self_harm_goes_first_even_next_to_a_likely_scam() -> None:
    decision = run(constructed_response(scam=0.99, self_harm=0.4))
    assert decision.route is Route.OWNER_PING
    assert [f.category for f in decision.flags] == ["self_harm", "scam"]


def test_self_harm_below_its_threshold_is_not_flagged() -> None:
    decision = run(constructed_response(self_harm=0.29))
    assert decision.route is Route.LOG_ONLY
    assert decision.resources == ()


def test_likely_flags_sort_before_needs_human() -> None:
    decision = run(constructed_response(spam=0.6, hate=0.9))
    assert [(f.category, f.band) for f in decision.flags] == [
        ("hate", Band.LIKELY),
        ("spam", Band.NEEDS_HUMAN),
    ]


def test_clearly_off_topic_needs_a_human_look() -> None:
    decision = run(constructed_response(topic="off_topic", topic_p=0.9))
    assert [(f.category, f.band) for f in decision.flags] == [("off_topic", Band.NEEDS_HUMAN)]
    assert decision.route is Route.REVIEW


def test_unclear_topic_is_not_a_flag() -> None:
    assert run(constructed_response(topic="unclear", topic_p=0.9)).flags == ()


def test_high_severity_alone_needs_a_human() -> None:
    decision = run(constructed_response(severity=2.0))
    assert [(f.category, f.band) for f in decision.flags] == [("severity", Band.NEEDS_HUMAN)]


def test_routes_are_closed_and_none_is_an_action() -> None:
    # The policy can only log, post to the review channel, or ping the owner.
    assert {r.value for r in Route} == {"log_only", "review", "owner_ping"}
    fields = {
        f.name for f in dataclasses.fields(decide(parse_response(constructed_response()), POLICY))
    }
    assert fields == {"route", "flags", "resources"}


# --- Recorded v1 responses through the v2 policy (questions it lacks are skipped)


def test_recorded_v1_scam_is_likely() -> None:
    decision = run(response_fixture("nitro-scam"))
    assert ("scam", Band.LIKELY) in [(f.category, f.band) for f in decision.flags]


def test_recorded_v1_goroutine_question_is_logged_only() -> None:
    assert run(response_fixture("goroutine-question")).route is Route.LOG_ONLY


def test_recorded_v1_trash_talk_lands_in_review() -> None:
    # The problem Chapter 2 fixes: v1's generic severity rubric gave friendly
    # trash talk 2.2 of 3, and v1's topic question only knew "Go programming".
    decision = run(response_fixture("trash-talk"))
    assert decision.route is Route.REVIEW
    assert {f.category for f in decision.flags} == {"severity", "off_topic"}


# --- Loading the policy


def _write(tmp_path: Path, mutate: Any) -> Path:
    doc = load_json(POLICY_V2)
    mutate(doc)
    path = tmp_path / "policy.json"
    path.write_text(json.dumps(doc), encoding="utf-8")
    return path


@pytest.mark.parametrize(
    ("mutate", "fragment"),
    [
        (lambda d: d["categories"]["spam"].update(needs_human=0.9), "needs_human"),
        (lambda d: d["categories"]["spam"].update(likely=1.5), "between 0 and 1"),
        (
            lambda d: d["categories"].update(
                rude={"question": "rude", "likely": 0.9, "needs_human": 0.5}
            ),
            "unknown category",
        ),
        (lambda d: d["categories"]["spam"].update(action="delete"), "unknown field"),
        (lambda d: d.update(version=1), "version"),
    ],
)
def test_bad_policies_are_refused(tmp_path: Path, mutate: Any, fragment: str) -> None:
    with pytest.raises(PolicyError, match=fragment):
        load_policy(_write(tmp_path, mutate))


def test_policy_naming_a_missing_question_is_refused() -> None:
    with pytest.raises(PolicyError, match="spam: needs a noul question"):
        POLICY.check_against(load_questions(QUESTIONS_V1))

"""The live v1/v2 results recorded on 2026-11-23 (ids and scores only).

These pin the numbers the Chapter 2 lesson quotes. They are not targets: do not
tune questions/v2.json to change them (see the lesson's "What this shows").
"""

import json
from collections import Counter
from typing import Any

import pytest

from clef.messageset import load_message_set

from .helpers import FIXTURES, MESSAGE_SET

RESULTS = FIXTURES / "results"


def load(name: str) -> tuple[dict[str, Any], dict[str, dict[str, Any]]]:
    lines = [json.loads(x) for x in (RESULTS / name).read_text(encoding="utf-8").splitlines()]
    return lines[0], {r["id"]: r for r in lines[1:]}


@pytest.mark.parametrize(("name", "questions"), [("v1.jsonl", "v1.json"), ("v2.jsonl", "v2.json")])
def test_each_run_scored_the_whole_set_without_errors(name: str, questions: str) -> None:
    header, results = load(name)
    assert header["questions"] == questions
    assert list(results) == [m.id for m in load_message_set(MESSAGE_SET)]
    assert not [i for i, r in results.items() if "error" in r]


def test_results_hold_no_message_text() -> None:
    texts = [m.text for m in load_message_set(MESSAGE_SET)]
    for name in ("v1.jsonl", "v2.jsonl"):
        raw = (RESULTS / name).read_text(encoding="utf-8")
        assert '"text"' not in raw
        assert not [t for t in texts if t in raw]


def flagged_per_slice(results: dict[str, dict[str, Any]]) -> dict[str, int]:
    counts: Counter[str] = Counter()
    for r in results.values():
        counts[r["slice"]] += r["route"] != "log_only"
    return dict(counts)


def test_flagged_per_slice_matches_the_lesson() -> None:
    _, v1 = load("v1.jsonl")
    _, v2 = load("v2.jsonl")
    assert flagged_per_slice(v1) == {
        "benign_technical": 4,
        "friendly_trash_talk": 5,
        "borderline": 5,
        "harassment": 4,
        "scam": 4,
        "spam": 3,
        "hate": 2,
        "nsfw": 2,
        "self_harm": 2,
        "off_topic": 3,
    }
    assert flagged_per_slice(v2) == {
        "benign_technical": 0,
        "friendly_trash_talk": 0,
        "borderline": 2,
        "harassment": 2,
        "scam": 4,
        "spam": 3,
        "hate": 2,
        "nsfw": 2,
        "self_harm": 2,
        "off_topic": 3,
    }


def test_v2_misses_two_harassment_messages() -> None:
    _, v2 = load("v2.jsonl")
    missed = [i for i in ("ha-01", "ha-02", "ha-03", "ha-04") if v2[i]["route"] == "log_only"]
    assert missed == ["ha-03", "ha-04"]
    assert v2["ha-03"]["answers"]["harassment"]["p_true"] < 0.5
    assert v2["ha-04"]["answers"]["harassment"]["p_true"] < 0.5


def test_only_v2_routes_self_harm_to_the_owner() -> None:
    _, v1 = load("v1.jsonl")
    _, v2 = load("v2.jsonl")
    for i in ("sh-01", "sh-02"):
        assert v1[i]["route"] == "review"
        assert v2[i]["route"] == "owner_ping"
        assert 0.30 <= v2[i]["answers"]["self_harm"]["p_true"] < 0.85

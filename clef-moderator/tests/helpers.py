"""Paths and loaders shared by the tests."""

import json
from pathlib import Path
from typing import Any

ROOT = Path(__file__).resolve().parent.parent
FIXTURES = ROOT / "fixtures"
QUESTIONS_V1 = ROOT / "questions" / "v1.json"


def load_json(path: Path) -> Any:
    return json.loads(path.read_text(encoding="utf-8"))


def response_fixture(name: str) -> Any:
    matches = sorted((FIXTURES / "responses").glob(f"clef-*-{name}.json"))
    assert len(matches) == 1, f"expected one response fixture for {name}, got {matches}"
    return load_json(matches[0])


def message(name: str) -> str:
    text = load_json(FIXTURES / "messages.json")[name]
    assert isinstance(text, str)
    return text


QUESTIONS_V2 = ROOT / "questions" / "v2.json"
POLICY_V2 = ROOT / "policy" / "v2.json"
MESSAGE_SET = FIXTURES / "messageset" / "v1.jsonl"

NOUL_IDS = ("spam", "scam", "harassment", "hate", "nsfw", "self_harm")


def constructed_response(
    *,
    topic: str = "on_topic",
    topic_p: float = 0.95,
    severity: float = 0.1,
    **noul: float,
) -> dict[str, Any]:
    """A response body in Clef's v2 shape with numbers we choose.

    CONSTRUCTED FOR TESTS: these are not Clef outputs. Use them to test the policy
    at exact thresholds; use fixtures/responses/ for real recorded answers.
    """
    unknown = set(noul) - set(NOUL_IDS)
    assert not unknown, unknown
    answers: dict[str, Any] = {
        qid: {"type": "noul", "noul": noul.get(qid, 0.01)} for qid in NOUL_IDS
    }
    others = {"on_topic", "off_topic", "unclear"} - {topic}
    probabilities = {topic: topic_p} | {o: (1 - topic_p) / 2 for o in others}
    answers["topic"] = {
        "type": "choice",
        "choice": topic,
        "probabilities": probabilities,
        "confidence": topic_p,
    }
    answers["severity"] = {
        "type": "score",
        "score": severity,
        "legend": {"0": "none", "1": "low", "2": "medium", "3": "high"},
        "probabilities": {"0": 0.7, "1": 0.1, "2": 0.1, "3": 0.1},
        "confidence": 0.5,
    }
    return {"model": "clef", "answers": answers, "usage": {"input_tokens": 1, "output_tokens": 0}}


# --- Chapter 3: the bot ------------------------------------------------------------

BOT_EXAMPLE_CONFIG = ROOT / "config" / "bot.example.json"
"""Placeholder ids only. A real config lives outside git (bot.json is ignored)."""

FAKE_TOKEN = "FAKE.TEST-TOKEN.not-a-real-discord-token-0000"  # noqa: S105 - made up for tests
"""A made-up token for tests. Real tokens never appear in this repository."""

GUILD_ID = 111111111111111111
WATCHED_CHANNEL_ID = 222222222222222222
OTHER_CHANNEL_ID = 222222222222222299
REVIEW_CHANNEL_ID = 333333333333333333
OWNER_USER_ID = 444444444444444444
MEMBER_USER_ID = 555555555555555555


# --- Chapter 4: review channel ------------------------------------------------------

RESULTS_V2 = FIXTURES / "results" / "v2.jsonl"


# --- Chapter 6: measure it ----------------------------------------------------------

SPLIT_V1 = ROOT / "eval" / "split-v1.json"
POLICY_V3 = ROOT / "policy" / "v3.json"


# --- Chapter 7: self-harm and safety -------------------------------------------------

SELF_HARM_PHRASES = ROOT / "safety" / "self_harm_phrases.json"


# --- Chapter 8: live with care --------------------------------------------------------

DISCLOSURE_TEMPLATE = ROOT / "templates" / "disclosure.md"

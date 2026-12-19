"""Opt-in live check against a real Clef. Skipped unless CLEF_BASE_URL is set.

    CLEF_BASE_URL=http://<your-llama-server>:8000 uv run --frozen pytest -q -m live

The first call may take a minute or more while the server loads Clef.
"""

import os

import pytest

from clef.client import ChoiceAnswer, NoulAnswer, ScoreAnswer, load_questions
from clef.http import ClefClient

from .helpers import QUESTIONS_V1, message

pytestmark = [
    pytest.mark.live,
    pytest.mark.skipif(not os.environ.get("CLEF_BASE_URL"), reason="CLEF_BASE_URL is not set"),
]


def test_live_scam_scores_above_benign() -> None:
    client = ClefClient.from_env()
    questions = load_questions(QUESTIONS_V1)
    scam = client.ask(message("nitro-scam"), questions)
    benign = client.ask(message("goroutine-question"), questions)

    assert isinstance(scam.answers["scam"], NoulAnswer)
    assert isinstance(scam.answers["topic"], ChoiceAnswer)
    assert isinstance(scam.answers["severity"], ScoreAnswer)
    assert isinstance(benign.answers["scam"], NoulAnswer)
    # Loose on purpose: we check that the scores separate, not exact numbers.
    assert scam.answers["scam"].p_true > benign.answers["scam"].p_true

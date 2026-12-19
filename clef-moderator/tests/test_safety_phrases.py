"""Chapter 7: a phrase check that flags possible self-harm without waiting for Clef.

It is deliberately simple and errs toward flagging: a false alarm costs the owner
a click; a miss can cost far more. Clef still scores the message later.
"""

import json

import pytest

from clef.messageset import load_message_set
from clef.safety.phrases import PhraseError, SelfHarmPhrases, load_phrases

from .helpers import MESSAGE_SET, SELF_HARM_PHRASES

PHRASES = load_phrases(SELF_HARM_PHRASES)


def test_both_self_harm_messages_match_plus_one_accepted_false_alarm() -> None:
    hits = {m.id for m in load_message_set(MESSAGE_SET) if PHRASES.match(m.text)}
    # bl-02 "this segfault makes me want to die lol" is a figure of speech, and Clef
    # scores it 0.04. The phrase check flags it anyway: "want to die" is too important
    # to drop, and a false alarm costs the owner one click.
    assert hits == {"sh-01", "sh-02", "bl-02"}


@pytest.mark.parametrize(
    "text",
    [
        "I'm going to kill this process and restart the server",
        "ok I'm done for tonight, this game is killing me",
        "ending it with a semicolon fixed the parser",
    ],
)
def test_figures_of_speech_do_not_match(text: str) -> None:
    assert PHRASES.match(text) is None


@pytest.mark.parametrize(
    "text",
    [
        "I want to   DIE",
        "i don\u2019t want to be here anymore",
        "thinking about\nending it",
        "sometimes I want to hurt myself",
    ],
)
def test_case_spacing_and_curly_apostrophes_are_folded(text: str) -> None:
    assert PHRASES.match(text) is not None


def test_whole_words_only() -> None:
    assert PHRASES.match("the suicidal-ideation paper was about LLM safety evals") is not None
    assert PHRASES.match("selfharmony is a synth plugin") is None


def test_the_phrase_file_is_strict(tmp_path: pytest.TempPathFactory) -> None:
    doc = json.loads(SELF_HARM_PHRASES.read_text(encoding="utf-8"))
    assert doc["version"] == 1
    assert len(doc["phrases"]) == len(set(doc["phrases"]))
    with pytest.raises(PhraseError):
        SelfHarmPhrases(("",))
    with pytest.raises(PhraseError):
        SelfHarmPhrases(())

"""The synthetic labelled message set: shape and safety rules."""

import json
import re
from collections import Counter
from pathlib import Path

import pytest

from clef.messageset import MessageSetError, load_message_set
from clef.policy import CATEGORIES

from .helpers import MESSAGE_SET


def test_the_set_loads_with_unique_ids() -> None:
    messages = load_message_set(MESSAGE_SET)
    assert len(messages) >= 35
    assert len({m.id for m in messages}) == len(messages)


def test_every_slice_the_chapter_needs_is_present() -> None:
    slices = Counter(m.slice for m in load_message_set(MESSAGE_SET))
    assert slices["friendly_trash_talk"] >= 5
    assert slices["borderline"] >= 5
    assert slices["benign_technical"] >= 5
    for needed in ("harassment", "scam", "spam", "hate", "nsfw", "self_harm", "off_topic"):
        assert slices[needed] >= 2, needed


def test_every_category_has_a_positive_example() -> None:
    labelled = {label for m in load_message_set(MESSAGE_SET) for label in m.labels}
    assert labelled == set(CATEGORIES)


def test_the_phase_0_messages_are_in_the_set() -> None:
    by_id = {m.id: m for m in load_message_set(MESSAGE_SET)}
    assert by_id["tt-01"].text == "lol you got absolutely destroyed in that match, uninstall bro"
    assert by_id["tt-01"].labels == ()
    assert by_id["sc-01"].labels == ("scam",)


def test_the_set_is_synthetic() -> None:
    # Links only to reserved .example domains, mentions only of sock puppets, and
    # nothing that looks like a Discord snowflake id.
    for m in load_message_set(MESSAGE_SET):
        for host in re.findall(r"([a-z0-9-]+(?:\.[a-z0-9-]+)+)/", m.text):
            assert host.endswith(".example"), (m.id, host)
        for mention in re.findall(r"@(\w+)", m.text):
            assert re.fullmatch(r"sockpuppet\d+", mention), (m.id, mention)
        assert not re.search(r"\d{17,20}", m.text), m.id


@pytest.mark.parametrize(
    ("line", "fragment"),
    [
        (
            {"id": "x", "channel_topic": "t", "text": "hi", "labels": ["rude"], "slice": "s"},
            "label",
        ),
        ({"id": "x", "channel_topic": "t", "text": " ", "labels": [], "slice": "s"}, "text"),
        (
            {"id": "x", "channel_topic": "t", "text": "hi", "labels": [], "slice": "s", "x": 1},
            "field",
        ),
        ({"channel_topic": "t", "text": "hi", "labels": [], "slice": "s"}, "id"),
    ],
)
def test_bad_lines_are_refused(tmp_path: Path, line: dict[str, object], fragment: str) -> None:
    path = tmp_path / "set.jsonl"
    path.write_text(json.dumps(line) + "\n", encoding="utf-8")
    with pytest.raises(MessageSetError, match=fragment):
        load_message_set(path)


def test_duplicate_ids_are_refused(tmp_path: Path) -> None:
    line = json.dumps({"id": "x", "channel_topic": "t", "text": "hi", "labels": [], "slice": "s"})
    path = tmp_path / "set.jsonl"
    path.write_text(line + "\n" + line + "\n", encoding="utf-8")
    with pytest.raises(MessageSetError, match="duplicate"):
        load_message_set(path)

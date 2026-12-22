"""Chapter 6: a fixed, stratified tune/holdout split of the chapter 2 set."""

from collections import Counter

from clef.eval.split import Split, load_split, make_split
from clef.messageset import load_message_set

from .helpers import MESSAGE_SET, SPLIT_V1


def test_split_covers_every_message_once() -> None:
    messages = load_message_set(MESSAGE_SET)
    split = make_split(messages)
    assert set(split.tune) | set(split.holdout) == {m.id for m in messages}
    assert not set(split.tune) & set(split.holdout)


def test_split_is_stratified_by_slice() -> None:
    messages = load_message_set(MESSAGE_SET)
    split = make_split(messages)
    by_slice = Counter(m.slice for m in messages)
    tune_slice = Counter(m.slice for m in messages if m.id in split.tune)
    for name, total in by_slice.items():
        assert tune_slice[name] == (total + 1) // 2, name  # first of each pair goes to tune


def test_the_committed_split_file_is_what_make_split_gives() -> None:
    assert load_split(SPLIT_V1) == make_split(load_message_set(MESSAGE_SET))


def test_harassment_is_split_two_and_two() -> None:
    split = load_split(SPLIT_V1)
    assert {"ha-01", "ha-03"} <= set(split.tune)
    assert {"ha-02", "ha-04"} <= set(split.holdout)


def test_side_of() -> None:
    split = Split(tune=("a",), holdout=("b",))
    assert split.side_of("a") == "tune"
    assert split.side_of("b") == "holdout"

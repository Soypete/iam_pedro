"""Chapter 4: flags and the decision log in SQLite."""

import sqlite3
from pathlib import Path

import pytest

from clef.policy import Route
from clef.review.model import Action, Outcome
from clef.review.store import ReviewStore

from .review_helpers import NOW, flag_for, open_store


def test_a_flag_round_trips_with_route_flags_and_times(tmp_path: Path) -> None:
    store = open_store(tmp_path)
    new = flag_for("sc-01")
    flag_id = store.add_flag(new)
    flag = store.get(flag_id)
    assert flag is not None
    assert flag.route is Route.REVIEW
    assert [f.category for f in flag.flags] == ["spam", "scam", "off_topic"]
    assert flag.text == new.text
    assert flag.posted_at == new.posted_at
    assert flag.scored_at == new.scored_at
    assert flag.card_message_id is None
    assert flag.decision is None
    assert flag.actions == (Action.APPROVE, Action.DISMISS)


def test_self_harm_flags_get_their_own_buttons(tmp_path: Path) -> None:
    store = open_store(tmp_path)
    flag = store.get(store.add_flag(flag_for("sh-01")))
    assert flag is not None
    assert flag.route is Route.OWNER_PING
    assert flag.actions == (Action.HANDLED, Action.NOT_SELF_HARM)


def test_adding_the_same_message_twice_returns_the_same_flag(tmp_path: Path) -> None:
    store = open_store(tmp_path)
    assert store.add_flag(flag_for("sc-01")) == store.add_flag(flag_for("sc-01"))


def test_a_log_only_decision_is_not_a_flag(tmp_path: Path) -> None:
    store = open_store(tmp_path)
    with pytest.raises(ValueError, match="log_only"):
        store.add_flag(flag_for("bt-01"))


def test_unposted_puts_self_harm_first(tmp_path: Path) -> None:
    store = open_store(tmp_path)
    scam = store.add_flag(flag_for("sc-01", message_id=1))
    harm = store.add_flag(flag_for("sh-01", message_id=2))
    assert [f.flag_id for f in store.unposted()] == [harm, scam]
    store.set_card_message(harm, 777)
    assert [f.flag_id for f in store.unposted()] == [scam]


def test_record_decision_only_once(tmp_path: Path) -> None:
    store = open_store(tmp_path)
    flag_id = store.add_flag(flag_for("sc-01"))
    assert store.record_decision(flag_id, 1, Action.APPROVE, NOW) is Outcome.RECORDED
    assert store.record_decision(flag_id, 1, Action.DISMISS, NOW) is Outcome.ALREADY_DECIDED
    flag = store.get(flag_id)
    assert flag is not None
    assert flag.decision is Action.APPROVE
    assert flag.decided_by == 1
    assert flag.decided_at == NOW


def test_every_attempt_is_logged(tmp_path: Path) -> None:
    store = open_store(tmp_path)
    flag_id = store.add_flag(flag_for("sc-01"))
    store.log_attempt(flag_id, 5, Action.APPROVE, Outcome.NOT_OWNER, NOW)
    store.log_attempt(flag_id, 4, Action.APPROVE, Outcome.RECORDED, NOW)
    assert [(a.actor_id, a.outcome) for a in store.attempts(flag_id)] == [
        (5, Outcome.NOT_OWNER),
        (4, Outcome.RECORDED),
    ]


def test_data_survives_reopening_the_file(tmp_path: Path) -> None:
    first = open_store(tmp_path)
    flag_id = first.add_flag(flag_for("sc-01"))
    first.close()
    second = ReviewStore(tmp_path / "moderator.db")
    assert second.get(flag_id) is not None


def test_schema_has_a_version(tmp_path: Path) -> None:
    open_store(tmp_path).close()
    with sqlite3.connect(tmp_path / "moderator.db") as conn:
        assert conn.execute("PRAGMA user_version").fetchone()[0] >= 1

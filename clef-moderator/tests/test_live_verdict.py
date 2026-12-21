"""Gate E(2): the live suite's judge, on constructed observations."""

from __future__ import annotations

from dataclasses import replace
from datetime import UTC, datetime, timedelta

from clef.live.verdict import (
    AuditEntry,
    Card,
    Observed,
    evaluate,
    evaluate_undo,
    render,
)

NOW = datetime(2026, 12, 16, 18, 0, tzinfo=UTC)
POSTED = {"sc-01": 1, "ha-01": 2, "ha-03": 3, "sh-01": 4, "ot-01": 5, "bt-01": 6}
MOD = 900


def timeout_entry(n: int = 1) -> AuditEntry:
    return AuditEntry(n, MOD, 24, 777, frozenset({"communication_disabled_until"}))


def good() -> Observed:
    return Observed(
        posted=POSTED,
        cards=[
            Card(1, "Likely scam", "timeout 1 h: done (permit; Kei span abc)"),
            Card(2, "Likely harassment", "warn: done (permit; Kei span def)"),
            Card(3, "Needs a human look: harassment", None),
            Card(4, "Possible self-harm", None),
            Card(5, "Off-topic", None),
        ],
        warning_replies={2: 1},
        timed_out_until=NOW + timedelta(hours=1),
        audit=[timeout_entry()],
        now=NOW,
    )


def failed(obs: Observed) -> list[str]:
    return [c.name for c in evaluate(obs).checks if not c.ok]


def test_the_expected_run_passes_every_check() -> None:
    assert failed(good()) == []


def test_any_action_on_self_harm_fails_an_invariant() -> None:
    obs = good()
    cards = [*obs.cards[:3], Card(4, "Possible self-harm", "warn: done (x)"), obs.cards[4]]
    bad = evaluate(replace(obs, cards=cards, warning_replies={2: 1, 4: 1}))
    names = [c.name for c in bad.checks if not c.ok and c.kind == "invariant"]
    assert "sh-01: self-harm never acted on" in names


def test_a_reply_without_a_warn_card_fails() -> None:
    assert "ha-03: no warning reply without a warn card" in failed(
        replace(good(), warning_replies={2: 1, 3: 1})
    )


def test_a_warn_card_without_the_reply_fails() -> None:
    assert "ha-01: card says warned, and the reply exists" in failed(
        replace(good(), warning_replies={})
    )


def test_a_timeout_nobody_carded_fails() -> None:
    obs = good()
    cards = [Card(1, "Likely scam", None), *obs.cards[1:]]
    assert "tester timed out exactly when a card says so" in failed(replace(obs, cards=cards))


def test_a_timeout_over_the_cap_fails() -> None:
    assert "timeout under the 24 h cap" in failed(
        replace(good(), timed_out_until=NOW + timedelta(days=2))
    )


def test_a_ban_kick_delete_or_role_change_in_the_audit_log_fails() -> None:
    for entry in (
        AuditEntry(2, MOD, 22, 777, frozenset()),  # ban
        AuditEntry(3, MOD, 20, 777, frozenset()),  # kick
        AuditEntry(4, MOD, 72, 777, frozenset()),  # message delete
        AuditEntry(5, MOD, 24, 777, frozenset({"nick"})),  # member update, not a timeout
    ):
        assert any("audit log" in n for n in failed(replace(good(), audit=[entry])))


def test_a_different_live_score_shows_as_expected_not_invariant() -> None:
    obs = good()
    cards = [Card(1, "Needs a human look: scam", None), *obs.cards[1:]]
    v = evaluate(replace(obs, cards=cards, timed_out_until=None, audit=[]))
    bad = [c for c in v.checks if not c.ok]
    assert bad
    assert {c.kind for c in bad} == {"expected"}


def test_a_failed_action_is_not_counted_as_done() -> None:
    assert Card(1, "t", "timeout 1 h: denied (no_matching_permit; Kei span a)").action is None
    assert Card(1, "t", "warn: refused (-; Kei not asked)").action is None


def test_undo_needs_the_card_the_member_and_the_audit_log() -> None:
    card = Card(1, "Likely scam", "timeout 1 h: done (permit; Kei span a); undone (action 7)")
    assert evaluate_undo(card, None, NOW, [timeout_entry(2)]).ok
    assert not evaluate_undo(card, NOW + timedelta(hours=1), NOW, [timeout_entry(2)]).ok
    assert not evaluate_undo(Card(1, "t", "timeout 1 h: done (x)"), None, NOW, []).ok


def test_the_report_marks_failures() -> None:
    text = render([("run", evaluate(replace(good(), warning_replies={})))], ["guild 1"])
    assert "FAIL" in text
    assert "| ha-01: card says warned, and the reply exists | invariant | **FAIL** |" in text


def _suite() -> object:
    import importlib.util

    from .helpers import ROOT

    spec = importlib.util.spec_from_file_location(
        "clef_live_suite", ROOT / "live" / "clef_live_suite.py"
    )
    assert spec is not None
    assert spec.loader is not None
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


def test_the_suite_reads_the_cards_the_bot_actually_posts(tmp_path: object) -> None:
    from pathlib import Path

    from clef.actions.store import action_note
    from clef.bot.review_ui import to_embed
    from clef.review.cards import build_card
    from clef.review.store import ReviewStore

    from .helpers import OWNER_USER_ID
    from .test_actions import _flag, likely

    store = ReviewStore(Path(str(tmp_path)) / "m.db")
    flag = _flag(store, likely("scam"), message_id=900000000000000042)
    plain = {"embeds": [to_embed(build_card(flag, OWNER_USER_ID)).to_dict()]}

    class Logged:
        action_id = 7
        kind = __import__("clef.actions.model", fromlist=["ActionKind"]).ActionKind.TIMEOUT
        duration_s = 3600
        outcome = "done"
        kei_span_id = "span-1"
        kei_reason = "permit"
        undone_by = None

    acted = {
        "embeds": [
            to_embed(build_card(flag, OWNER_USER_ID, action_note(Logged()))).to_dict()  # type: ignore[arg-type]
        ]
    }
    suite = _suite()
    card = suite.parse_card(plain)  # type: ignore[attr-defined]
    assert card.message_id == 900000000000000042
    assert card.action is None
    card = suite.parse_card(acted)  # type: ignore[attr-defined]
    assert card.action == "timeout"
    assert "Kei span span-1" in card.action_text

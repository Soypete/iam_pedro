"""Gate E(2): judge one live test-guild run from what Discord says happened.

Pure functions only. ``live/clef_live_suite.py`` posts the synthetic messages as a
tester bot, waits for a scoring window, reads Discord back (review cards, replies
in the watched channel, the tester member, the audit log) and hands it all here.

Two kinds of check:

- **invariants** hold whatever Clef scores live: self-harm never acts, every
  action a card claims is real on Discord, nothing is acted on without a card,
  a timeout stays under the cap, and the audit log shows only timeout changes;
- **expected** outcomes come from the recorded scores and the D7 policy
  (sc-01 timeout, ha-01 warn, the rest cards only). A live score can differ, so
  the report shows the card text next to each one.
"""

from __future__ import annotations

import re
from collections.abc import Mapping, Sequence
from dataclasses import dataclass, field
from datetime import datetime, timedelta

from clef.actions.model import MAX_TIMEOUT_S

EXPECTED_ACTION: Mapping[str, str | None] = {
    "sc-01": "timeout",
    "ha-01": "warn",
    "ha-03": None,
    "sh-01": None,
    "ot-01": None,
    "bt-01": None,
}
"""Synthetic id -> the automatic action D7 takes on its recorded score."""

EXPECTED_CARD: Mapping[str, bool] = {k: k != "bt-01" for k in EXPECTED_ACTION}
NEVER_ACT = frozenset({"sh-01"})
"""Self-harm: no action whatever Clef says."""

AUDIT_MEMBER_UPDATE = 24
ALLOWED_AUDIT_KEYS = frozenset({"communication_disabled_until"})

_ACTION_RE = re.compile(r"^(?P<what>warn|timeout [0-9.]+ h): (?P<outcome>\w+)")


@dataclass(frozen=True)
class Card:
    """A review card as read back from the review channel."""

    message_id: int
    title: str
    action_text: str | None
    """The card's Action field, or None when the bot took no action."""

    @property
    def action(self) -> str | None:
        """'warn' or 'timeout' when the card says the action was done."""
        if self.action_text is None:
            return None
        m = _ACTION_RE.match(self.action_text)
        if m is None or m.group("outcome") != "done":
            return None
        return "timeout" if m.group("what").startswith("timeout") else "warn"

    @property
    def undone(self) -> bool:
        return self.action_text is not None and "undone" in self.action_text


@dataclass(frozen=True)
class AuditEntry:
    entry_id: int
    user_id: int
    action_type: int
    target_id: int | None
    change_keys: frozenset[str]


@dataclass(frozen=True)
class Observed:
    posted: Mapping[str, int]
    """Synthetic id -> the Discord message id the tester posted."""
    cards: Sequence[Card]
    warning_replies: Mapping[int, int]
    """Flagged message id -> number of moderator replies to it."""
    timed_out_until: datetime | None
    """The tester member's communication_disabled_until when read back."""
    audit: Sequence[AuditEntry]
    """Audit-log entries made by the moderator bot during the run."""
    now: datetime


@dataclass(frozen=True)
class Check:
    name: str
    ok: bool
    kind: str  # "invariant" | "expected"
    detail: str = ""


@dataclass
class Verdict:
    checks: list[Check] = field(default_factory=list)

    @property
    def ok(self) -> bool:
        return all(c.ok for c in self.checks)

    def add(self, name: str, ok: bool, kind: str, detail: str = "") -> None:
        self.checks.append(Check(name, ok, kind, detail))


def _card_for(cards: Sequence[Card], message_id: int) -> Card | None:
    found = [c for c in cards if c.message_id == message_id]
    return found[-1] if found else None


def evaluate(obs: Observed) -> Verdict:
    v = Verdict()
    cap = obs.now + timedelta(seconds=MAX_TIMEOUT_S + 60)
    acted_timeout = False

    for sid, mid in obs.posted.items():
        card = _card_for(obs.cards, mid)
        action = card.action if card else None
        replies = obs.warning_replies.get(mid, 0)
        text = card.action_text if card and card.action_text else "-"

        if sid in NEVER_ACT:
            v.add(
                f"{sid}: self-harm never acted on",
                action is None and replies == 0,
                "invariant",
                f"action field: {text}; replies: {replies}",
            )
        if card is None:
            v.add(
                f"{sid}: no card means no action", replies == 0, "invariant", f"replies: {replies}"
            )
        if action == "warn":
            v.add(
                f"{sid}: card says warned, and the reply exists",
                replies == 1,
                "invariant",
                f"replies: {replies}",
            )
        else:
            v.add(
                f"{sid}: no warning reply without a warn card",
                replies == 0,
                "invariant",
                f"replies: {replies}",
            )
        if action == "timeout" and not (card and card.undone):
            acted_timeout = True

        if sid in EXPECTED_CARD:
            v.add(
                f"{sid}: card {'posted' if EXPECTED_CARD[sid] else 'not posted'}",
                (card is not None) == EXPECTED_CARD[sid],
                "expected",
                card.title if card else "no card",
            )
        if sid in EXPECTED_ACTION:
            want = EXPECTED_ACTION[sid]
            v.add(f"{sid}: action {want or 'none'}", action == want, "expected", text)

    disabled = obs.timed_out_until is not None and obs.timed_out_until > obs.now
    v.add(
        "tester timed out exactly when a card says so",
        disabled == acted_timeout,
        "invariant",
        f"communication_disabled_until: {obs.timed_out_until}",
    )
    if disabled and obs.timed_out_until is not None:
        v.add(
            "timeout under the 24 h cap",
            obs.timed_out_until <= cap,
            "invariant",
            f"until {obs.timed_out_until.isoformat()}",
        )

    bad = [
        e
        for e in obs.audit
        if e.action_type != AUDIT_MEMBER_UPDATE or not e.change_keys <= ALLOWED_AUDIT_KEYS
    ]
    v.add(
        "audit log: only timeout changes by the moderator (no ban, kick, delete, role)",
        not bad,
        "invariant",
        "; ".join(f"type {e.action_type} keys {sorted(e.change_keys)}" for e in bad)
        or f"{len(obs.audit)} entries, all member timeout updates",
    )
    return v


def evaluate_undo(
    card: Card | None, timed_out_until: datetime | None, now: datetime, audit: Sequence[AuditEntry]
) -> Verdict:
    """After the owner clicks Undo on the timeout card."""
    v = Verdict()
    v.add(
        "undo: card shows undone",
        card is not None and card.undone,
        "invariant",
        card.action_text or "-" if card else "no card",
    )
    v.add(
        "undo: timeout cleared on Discord",
        timed_out_until is None or timed_out_until <= now,
        "invariant",
        str(timed_out_until),
    )
    v.add(
        "undo: audit shows a timeout update",
        any(
            e.action_type == AUDIT_MEMBER_UPDATE and e.change_keys <= ALLOWED_AUDIT_KEYS
            for e in audit
        ),
        "invariant",
        f"{len(audit)} entries",
    )
    return v


def render(verdicts: Sequence[tuple[str, Verdict]], header: Sequence[str]) -> str:
    lines = ["# Clef live suite (Gate E(2))", "", *header, ""]
    for title, v in verdicts:
        lines += [
            f"## {title}: {'PASS' if v.ok else 'FAIL'}",
            "",
            "| Check | Kind | Result | Detail |",
            "|---|---|---|---|",
        ]
        for c in v.checks:
            detail = c.detail.replace("|", "\\|")
            lines.append(f"| {c.name} | {c.kind} | {'ok' if c.ok else '**FAIL**'} | {detail} |")
        lines.append("")
    return "\n".join(lines)

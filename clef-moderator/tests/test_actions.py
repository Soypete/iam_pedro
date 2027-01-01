"""Deployment: the governed action layer. No network; Kei and Discord are fakes.

The tests that matter most prove what never reaches Discord: self-harm,
"needs a human look", stale flags, anything outside the allow-list or the cap,
and anything Kei did not permit.
"""

from __future__ import annotations

import asyncio
import json
import sqlite3
from collections.abc import Coroutine
from dataclasses import dataclass, field, replace
from datetime import UTC, datetime, timedelta
from pathlib import Path
from typing import Any

import pytest

from clef.actions.executor import ActionExecutor
from clef.actions.kei import AuthzResult
from clef.actions.model import (
    ALLOWED_ACTIONS,
    AUTOMATIC_ACTIONS,
    MAX_TIMEOUT_S,
    ActionKind,
    ActionRefusedError,
    PlannedAction,
)
from clef.actions.plan import plan_action
from clef.actions.policy import ActionPolicyError, load_action_policy, parse_action_policy
from clef.actions.runner import ActionRunner
from clef.actions.store import ActionLog, action_note, prior_likely_flags
from clef.db import MIGRATIONS, connect, ts
from clef.policy import Band, Decision, Flag, Route
from clef.review.cards import build_card
from clef.review.model import NewFlag, StoredFlag
from clef.review.store import ReviewStore

from .helpers import ROOT

NOW = datetime(2026, 12, 14, 12, 0, 0, tzinfo=UTC)
OWNER = 444444444444444444
MEMBER = 555555555555555555
GUILD = 111111111111111111
CHANNEL = 222222222222222222
POLICY = load_action_policy(ROOT / "policy" / "actions.v1.json")


def _flag(
    store: ReviewStore,
    *flags: Flag,
    route: Route = Route.REVIEW,
    message_id: int = 900000000000000001,
    author: int = MEMBER,
    source: str = "clef",
    posted_at: datetime = NOW - timedelta(minutes=5),
    scored_at: datetime = NOW - timedelta(minutes=1),
) -> StoredFlag:
    flag_id = store.add_flag(
        NewFlag(
            message_id=message_id,
            guild_id=GUILD,
            channel_id=CHANNEL,
            author_id=author,
            jump_url=f"https://discord.com/channels/{GUILD}/{CHANNEL}/{message_id}",
            text="synthetic test message",
            posted_at=posted_at,
            scored_at=scored_at,
            decision=Decision(route, flags, ()),
            source=source,
        )
    )
    stored = store.get(flag_id)
    assert stored is not None
    return stored


def likely(category: str, value: float = 0.95) -> Flag:
    return Flag(category, Band.LIKELY, value)


def needs_human(category: str, value: float = 0.6) -> Flag:
    return Flag(category, Band.NEEDS_HUMAN, value)


@dataclass
class FakeAuthorizer:
    permit: bool = True
    calls: list[PlannedAction] = field(default_factory=list)

    async def authorize(self, action: PlannedAction) -> AuthzResult:
        self.calls.append(action)
        span = f"span-{len(self.calls)}"
        if self.permit:
            return AuthzResult(True, span, "permit", "ks_1", "pol_1", "7")
        return AuthzResult(False, span, "no_matching_permit", "ks_1")


@dataclass
class FakeDiscord:
    fail: bool = False
    timeouts: list[tuple[int, int, datetime | None]] = field(default_factory=list)
    replies: list[tuple[int, int, int, str]] = field(default_factory=list)

    async def set_timeout(
        self, guild_id: int, user_id: int, until: datetime | None, reason: str
    ) -> None:
        if self.fail:
            raise RuntimeError("discord said no")
        self.timeouts.append((guild_id, user_id, until))

    async def warning_reply(self, channel_id: int, message_id: int, user_id: int, text: str) -> int:
        if self.fail:
            raise RuntimeError("discord said no")
        self.replies.append((channel_id, message_id, user_id, text))
        return 700000000000000000 + len(self.replies)

    @property
    def touched(self) -> bool:
        return bool(self.timeouts or self.replies)


class CrashingDiscord(FakeDiscord):
    """The call reaches Discord, then the process dies before the result is logged."""

    async def set_timeout(
        self, guild_id: int, user_id: int, until: datetime | None, reason: str
    ) -> None:
        self.timeouts.append((guild_id, user_id, until))
        raise SystemExit(1)


@dataclass
class Rig:
    store: ReviewStore
    kei: FakeAuthorizer
    discord: FakeDiscord
    executor: ActionExecutor
    runner: ActionRunner


def rig(tmp_path: Path, *, permit: bool = True, fail: bool = False) -> Rig:
    store = ReviewStore(tmp_path / "m.db")
    kei, discord = FakeAuthorizer(permit), FakeDiscord(fail)
    executor = ActionExecutor(
        ActionLog(store.conn),
        kei,
        discord,
        owner_user_id=OWNER,
        rules_url="https://example.invalid/rules",
        warn_min_interval_s=POLICY.warn_min_interval_s,
        clock=lambda: NOW,
    )
    runner = ActionRunner(POLICY, executor, prior_likely_flags(store.conn), lambda: NOW)
    return Rig(store, kei, discord, executor, runner)


def run[T](coro: Coroutine[Any, Any, T]) -> T:
    return asyncio.run(coro)


# --- The allow-list and the cap ---------------------------------------------


def test_the_allow_list_is_exactly_warn_timeout_and_their_undos() -> None:
    assert {k.value for k in ALLOWED_ACTIONS} == {
        "warn",
        "timeout",
        "clear_timeout",
        "retract_warning",
    }
    assert {ActionKind.WARN, ActionKind.TIMEOUT} == AUTOMATIC_ACTIONS
    for permanent in ("ban", "kick", "delete", "temp_ban", "role", "dm"):
        with pytest.raises(ValueError, match="is not a valid ActionKind"):
            ActionKind(permanent)


def test_the_hard_cap_is_24_hours() -> None:
    assert MAX_TIMEOUT_S == 86400


@pytest.mark.parametrize("seconds", [0, 59, MAX_TIMEOUT_S + 1, 28 * 86400])
def test_timeouts_outside_the_cap_are_refused(seconds: int) -> None:
    with pytest.raises(ActionRefusedError):
        PlannedAction(ActionKind.TIMEOUT, "spam", 1, GUILD, CHANNEL, 1, MEMBER, seconds)


def test_a_warning_takes_no_duration() -> None:
    with pytest.raises(ActionRefusedError):
        PlannedAction(ActionKind.WARN, "spam", 1, GUILD, CHANNEL, 1, MEMBER, 60)


# --- The action policy file --------------------------------------------------


def test_the_shipped_policy_matches_the_spec_defaults() -> None:
    timeout_1h = (ActionKind.TIMEOUT, 3600)
    for category in ("spam", "scam"):
        step = POLICY.categories[category].likely
        assert (step.kind, step.duration_s) == timeout_1h
    for category in ("harassment", "hate"):
        rules = POLICY.categories[category]
        assert rules.likely.kind is ActionKind.WARN
        assert rules.repeat is not None
        assert rules.repeat.within_s == 86400
        assert (rules.repeat.step.kind, rules.repeat.step.duration_s) == timeout_1h
    assert POLICY.categories["nsfw"].likely.kind is ActionKind.WARN
    assert "self_harm" not in POLICY.categories
    assert POLICY.max_action_latency_s == 900


def _doc(**categories: object) -> dict[str, object]:
    return {"version": 1, "categories": categories}


@pytest.mark.parametrize(
    ("categories", "message"),
    [
        ({"self_harm": {"likely": {"action": "warn"}}}, "never actioned"),
        ({"spam": {"likely": {"action": "ban"}}}, "unknown action"),
        ({"spam": {"likely": {"action": "clear_timeout"}}}, "can't be automatic"),
        ({"spam": {"likely": {"action": "timeout", "duration_s": 90000}}}, "hard cap"),
        ({"off_topic": {"likely": {"action": "warn"}}}, "not a scored category"),
        ({"spam": {"needs_human": {"action": "warn"}}}, "expected"),
    ],
)
def test_a_policy_file_cannot_widen_what_the_bot_does(
    categories: dict[str, object], message: str
) -> None:
    with pytest.raises(ActionPolicyError, match=message):
        parse_action_policy(_doc(**categories))


# --- The planner: what never becomes an action ---------------------------------


def test_self_harm_cards_never_act(tmp_path: Path) -> None:
    r = rig(tmp_path)
    flag = _flag(r.store, needs_human("self_harm", 0.4), likely("scam"), route=Route.OWNER_PING)
    assert plan_action(flag, POLICY, prior_likely_flags(r.store.conn), NOW) is None


def test_a_self_harm_flag_on_a_review_card_still_never_acts(tmp_path: Path) -> None:
    r = rig(tmp_path)
    flag = _flag(r.store, likely("scam"), Flag("self_harm", Band.LIKELY, 0.9))
    assert plan_action(flag, POLICY, prior_likely_flags(r.store.conn), NOW) is None


def test_a_phrase_check_card_never_acts(tmp_path: Path) -> None:
    r = rig(tmp_path)
    flag = _flag(r.store, likely("scam"), source="phrase")
    assert plan_action(flag, POLICY, prior_likely_flags(r.store.conn), NOW) is None


@pytest.mark.parametrize("category", ["spam", "scam", "harassment", "hate", "nsfw"])
def test_needs_a_human_look_never_acts(tmp_path: Path, category: str) -> None:
    r = rig(tmp_path)
    flag = _flag(r.store, needs_human(category, 0.84))
    assert plan_action(flag, POLICY, prior_likely_flags(r.store.conn), NOW) is None


def test_off_topic_and_severity_are_cards_only(tmp_path: Path) -> None:
    r = rig(tmp_path)
    flag = _flag(
        r.store, Flag("off_topic", Band.NEEDS_HUMAN, 0.9), Flag("severity", Band.NEEDS_HUMAN, 2.5)
    )
    assert plan_action(flag, POLICY, prior_likely_flags(r.store.conn), NOW) is None


def test_a_flag_scored_too_late_is_a_card_only(tmp_path: Path) -> None:
    r = rig(tmp_path)
    flag = _flag(r.store, likely("scam"), posted_at=NOW - timedelta(seconds=901))
    assert plan_action(flag, POLICY, prior_likely_flags(r.store.conn), NOW) is None


def test_scam_likely_is_a_one_hour_timeout(tmp_path: Path) -> None:
    r = rig(tmp_path)
    flag = _flag(r.store, likely("scam"), needs_human("spam"))
    planned = plan_action(flag, POLICY, prior_likely_flags(r.store.conn), NOW)
    assert planned is not None
    assert (planned.kind, planned.duration_s, planned.category) == (
        ActionKind.TIMEOUT,
        3600,
        "scam",
    )
    assert planned.user_id == MEMBER


def test_harassment_warns_first_then_times_out_within_24_hours(tmp_path: Path) -> None:
    r = rig(tmp_path)
    prior = prior_likely_flags(r.store.conn)
    first = _flag(r.store, likely("harassment"), message_id=900000000000000001)
    planned = plan_action(first, POLICY, prior, NOW)
    assert planned is not None
    assert planned.kind is ActionKind.WARN
    second = _flag(r.store, likely("harassment"), message_id=900000000000000002)
    planned = plan_action(second, POLICY, prior, NOW)
    assert planned is not None
    assert planned.kind is ActionKind.TIMEOUT
    other = _flag(r.store, likely("harassment"), message_id=900000000000000003, author=MEMBER + 1)
    planned = plan_action(other, POLICY, prior, NOW)
    assert planned is not None
    assert planned.kind is ActionKind.WARN


def test_the_strongest_step_wins(tmp_path: Path) -> None:
    r = rig(tmp_path)
    flag = _flag(r.store, likely("nsfw"), likely("spam"))
    planned = plan_action(flag, POLICY, prior_likely_flags(r.store.conn), NOW)
    assert planned is not None
    assert planned.kind is ActionKind.TIMEOUT


# --- The executor: Kei first, then Discord, always logged ------------------------


def _timeout(flag_id: int = 1, category: str = "scam") -> PlannedAction:
    return PlannedAction(ActionKind.TIMEOUT, category, flag_id, GUILD, CHANNEL, 2, MEMBER, 3600)


def test_a_permitted_timeout_reaches_discord_with_the_capped_end_time(tmp_path: Path) -> None:
    r = rig(tmp_path)
    logged = run(r.executor.execute(_timeout()))
    assert r.discord.timeouts == [(GUILD, MEMBER, NOW + timedelta(hours=1))]
    assert logged.outcome == "done"
    assert logged.kei_span_id == "span-1"


def test_a_kei_deny_means_nothing_reaches_discord(tmp_path: Path) -> None:
    r = rig(tmp_path, permit=False)
    logged = run(r.executor.execute(_timeout()))
    assert not r.discord.touched
    assert logged.outcome == "denied"
    assert logged.kei_reason == "no_matching_permit"


def test_self_harm_never_reaches_kei_or_discord(tmp_path: Path) -> None:
    r = rig(tmp_path)
    with pytest.raises(ActionRefusedError):
        run(r.executor.execute(_timeout(category="self_harm")))
    assert r.kei.calls == []
    assert not r.discord.touched


@pytest.mark.parametrize("kind", [ActionKind.CLEAR_TIMEOUT, ActionKind.RETRACT_WARNING])
def test_undo_kinds_cannot_be_executed_automatically(tmp_path: Path, kind: ActionKind) -> None:
    r = rig(tmp_path)
    with pytest.raises(ActionRefusedError):
        run(r.executor.execute(PlannedAction(kind, "scam", 1, GUILD, CHANNEL, 2, MEMBER)))
    assert r.kei.calls == []
    assert not r.discord.touched


def test_one_try_per_flag(tmp_path: Path) -> None:
    r = rig(tmp_path)
    first = run(r.executor.execute(_timeout()))
    again = run(r.executor.execute(_timeout()))
    assert first == again
    assert len(r.kei.calls) == 1
    assert len(r.discord.timeouts) == 1


def test_warnings_are_rate_limited_per_member(tmp_path: Path) -> None:
    r = rig(tmp_path)
    warn = PlannedAction(ActionKind.WARN, "nsfw", 1, GUILD, CHANNEL, 2, MEMBER)
    run(r.executor.execute(warn))
    second = run(r.executor.execute(replace(warn, flag_id=2, message_id=3)))
    assert second.outcome == "refused"
    assert len(r.discord.replies) == 1
    assert len(r.kei.calls) == 1


def test_a_warning_mentions_only_the_author_and_links_the_rules(tmp_path: Path) -> None:
    r = rig(tmp_path)
    run(r.executor.execute(PlannedAction(ActionKind.WARN, "nsfw", 1, GUILD, CHANNEL, 2, MEMBER)))
    ((channel, message, user, text),) = r.discord.replies
    assert (channel, message, user) == (CHANNEL, 2, MEMBER)
    assert f"<@{MEMBER}>" in text
    assert "https://example.invalid/rules" in text
    assert "@everyone" not in text


def test_a_discord_failure_is_logged_not_retried(tmp_path: Path) -> None:
    r = rig(tmp_path, fail=True)
    logged = run(r.executor.execute(_timeout()))
    assert logged.outcome == "failed"


def test_a_crash_between_acting_and_logging_leaves_one_started_row(tmp_path: Path) -> None:
    store = ReviewStore(tmp_path / "m.db")
    kei, discord = FakeAuthorizer(), CrashingDiscord()
    executor = ActionExecutor(
        ActionLog(store.conn),
        kei,
        discord,
        owner_user_id=OWNER,
        rules_url="https://example.invalid/rules",
        warn_min_interval_s=POLICY.warn_min_interval_s,
        clock=lambda: NOW,
    )
    with pytest.raises(SystemExit):
        run(executor.execute(_timeout()))
    # Exactly one row, and it says the try started: the result is unknown.
    assert [row["outcome"] for row in store.conn.execute("SELECT outcome FROM actions")] == [
        "started"
    ]
    assert discord.timeouts == [(GUILD, MEMBER, NOW + timedelta(hours=1))]
    store.close()

    # A restart on the same database: the leftover row is the one try per flag.
    store2 = ReviewStore(tmp_path / "m.db")
    flag = _flag(store2, likely("scam"))
    assert flag.flag_id == 1
    kei2, discord2 = FakeAuthorizer(), FakeDiscord()
    executor2 = ActionExecutor(
        ActionLog(store2.conn),
        kei2,
        discord2,
        owner_user_id=OWNER,
        rules_url="https://example.invalid/rules",
        warn_min_interval_s=POLICY.warn_min_interval_s,
        clock=lambda: NOW,
    )
    prior = prior_likely_flags(store2.conn)
    # Within max_action_latency_s: no second warning or time-out.
    within = ActionRunner(POLICY, executor2, prior, lambda: NOW)
    again = run(within.for_flag(flag))
    assert again is not None
    assert again.outcome == "started"
    assert not discord2.touched
    assert kei2.calls == []
    # Later than the window: the flag is stale, but the try still stands.
    late_now = NOW + timedelta(seconds=POLICY.max_action_latency_s + 60)
    after = ActionRunner(POLICY, executor2, prior, lambda: late_now)
    stale = run(after.for_flag(flag))
    assert stale is not None
    assert stale.outcome == "started"
    assert not discord2.touched
    assert kei2.calls == []
    # And the executor itself never acts twice on the same flag.
    direct = run(executor2.execute(_timeout()))
    assert direct.outcome == "started"
    assert not discord2.touched
    assert kei2.calls == []


def test_a_leftover_started_row_is_shown_as_unknown_without_undo(tmp_path: Path) -> None:
    r = rig(tmp_path)
    started = r.executor.log.start(_timeout(), NOW, AuthzResult(True, "span-1", "permit", "ks_1"))
    logged = r.executor.log.get(started)
    assert logged is not None
    note = action_note(logged)
    assert note.text == "timeout 1 h: started, result unknown, check the member in Discord"
    assert note.acted is False
    assert note.undoable is False
    flag = _flag(r.store, likely("scam"))
    card = build_card(flag, OWNER, note)
    assert ("Action", note.text) in card.fields
    assert not any(b.custom_id.startswith("act:undo:") for b in card.buttons)
    done, message = run(r.executor.undo(started, OWNER))
    assert not done
    assert "did not happen" in message


def test_start_then_finish_updates_the_same_row(tmp_path: Path) -> None:
    r = rig(tmp_path)
    started = r.executor.log.start(_timeout(), NOW, AuthzResult(True, "span-1", "permit", "ks_1"))
    finished = r.executor.log.finish(started, "done", reply_id=7)
    assert finished == started
    rows = r.store.conn.execute(
        "SELECT action_id, outcome, reply_id FROM actions ORDER BY action_id"
    ).fetchall()
    assert [tuple(row) for row in rows] == [(started, "done", 7)]


def test_the_normal_path_writes_one_row_with_the_final_outcome(tmp_path: Path) -> None:
    r = rig(tmp_path)
    logged = run(r.executor.execute(_timeout()))
    assert logged.outcome == "done"
    rows = r.store.conn.execute(
        "SELECT action_id, outcome FROM actions ORDER BY action_id"
    ).fetchall()
    assert [tuple(row) for row in rows] == [(logged.action_id, "done")]


# --- Undo --------------------------------------------------------------------------


def test_only_the_owner_can_undo(tmp_path: Path) -> None:
    r = rig(tmp_path)
    logged = run(r.executor.execute(_timeout()))
    done, _ = run(r.executor.undo(logged.action_id, MEMBER))
    assert not done
    assert len(r.discord.timeouts) == 1


def test_undo_clears_the_timeout_through_kei_and_only_once(tmp_path: Path) -> None:
    r = rig(tmp_path)
    logged = run(r.executor.execute(_timeout()))
    done, _ = run(r.executor.undo(logged.action_id, OWNER))
    assert done
    assert r.discord.timeouts[-1] == (GUILD, MEMBER, None)
    assert [c.kind for c in r.kei.calls] == [ActionKind.TIMEOUT, ActionKind.CLEAR_TIMEOUT]
    again, message = run(r.executor.undo(logged.action_id, OWNER))
    assert not again
    assert "Already" in message
    original = r.executor.log.get(logged.action_id)
    assert original is not None
    assert original.undone_by is not None


class UnreachableAuthorizer(FakeAuthorizer):
    async def authorize(self, action: PlannedAction) -> AuthzResult:
        self.calls.append(action)
        return AuthzResult(False, "offline-span", "proxy_unreachable", unavailable=True)


def test_new_action_fails_closed_when_kei_is_unreachable(tmp_path: Path) -> None:
    r = rig(tmp_path)
    r.executor._authorizer = UnreachableAuthorizer()
    result = run(r.executor.execute(_timeout()))
    assert result.outcome == "denied"
    assert result.kei_reason == "proxy_unreachable"
    assert not r.discord.touched


def test_owner_can_undo_when_kei_is_unreachable(tmp_path: Path) -> None:

    r = rig(tmp_path)
    original = run(r.executor.execute(_timeout()))
    r.executor._authorizer = UnreachableAuthorizer()
    done, _ = run(r.executor.undo(original.action_id, OWNER))
    assert done
    assert r.discord.timeouts[-1] == (GUILD, MEMBER, None)
    undo = r.executor.log.get(original.action_id)
    assert undo is not None
    assert undo.undone_by is not None
    record = r.executor.log.get(undo.undone_by)
    assert record is not None
    assert record.kei_reason == "without_permit:proxy_unreachable"
    assert "without a permit" in action_note(undo).text


@pytest.mark.parametrize(
    "reason", ["no_matching_permit", "malformed_response", "proxy_unreachable"]
)
def test_undo_without_trusted_outage_is_denied(tmp_path: Path, reason: str) -> None:
    class Denied(FakeAuthorizer):
        async def authorize(self, action: PlannedAction) -> AuthzResult:
            return AuthzResult(False, "span", reason)

    r = rig(tmp_path)
    original = run(r.executor.execute(_timeout()))
    r.executor._authorizer = Denied()
    done, _ = run(r.executor.undo(original.action_id, OWNER))
    assert not done
    assert len(r.discord.timeouts) == 1


def test_outage_undo_requires_owner_and_record(tmp_path: Path) -> None:
    r = rig(tmp_path)
    original = run(r.executor.execute(_timeout()))
    r.executor._authorizer = UnreachableAuthorizer()
    assert not run(r.executor.undo(original.action_id, MEMBER))[0]
    assert not run(r.executor.undo(9999, OWNER))[0]
    assert len(r.discord.timeouts) == 1


def test_outage_undo_crash_after_log_before_discord(tmp_path: Path) -> None:
    r = rig(tmp_path)
    original = run(r.executor.execute(_timeout()))
    r.executor._authorizer = UnreachableAuthorizer()

    class CrashBeforeCall(FakeDiscord):
        async def set_timeout(
            self, guild_id: int, user_id: int, until: datetime | None, reason: str
        ) -> None:
            raise SystemExit(1)

    r.executor._discord = CrashBeforeCall()
    with pytest.raises(SystemExit):
        run(r.executor.undo(original.action_id, OWNER))
    row = r.store.conn.execute(
        "SELECT outcome, kei_reason FROM actions WHERE undo_of = ?", (original.action_id,)
    ).fetchone()
    assert tuple(row) == ("started", "without_permit:proxy_unreachable")


def test_undo_of_a_warning_posts_a_retraction(tmp_path: Path) -> None:
    r = rig(tmp_path)
    warn = PlannedAction(ActionKind.WARN, "nsfw", 1, GUILD, CHANNEL, 2, MEMBER)
    logged = run(r.executor.execute(warn))
    done, _ = run(r.executor.undo(logged.action_id, OWNER))
    assert done
    assert "withdrew" in r.discord.replies[-1][3]


def test_a_denied_action_has_nothing_to_undo(tmp_path: Path) -> None:
    r = rig(tmp_path, permit=False)
    logged = run(r.executor.execute(_timeout()))
    done, _ = run(r.executor.undo(logged.action_id, OWNER))
    assert not done


# --- The runner, end to end on stored flags ----------------------------------------


def test_only_the_likely_scam_reaches_discord(tmp_path: Path) -> None:
    r = rig(tmp_path)
    self_harm = _flag(
        r.store,
        needs_human("self_harm", 0.4),
        route=Route.OWNER_PING,
        message_id=900000000000000011,
    )
    human = _flag(r.store, needs_human("harassment"), message_id=900000000000000012)
    scam = _flag(r.store, likely("scam"), message_id=900000000000000013, author=MEMBER + 7)
    results = [run(r.runner.for_flag(f)) for f in (self_harm, human, scam)]
    assert results[0] is None
    assert results[1] is None
    assert r.discord.timeouts == [(GUILD, MEMBER + 7, NOW + timedelta(hours=1))]
    assert [c.flag_id for c in r.kei.calls] == [scam.flag_id]
    rows = r.store.conn.execute(
        "SELECT flag_id, kind, outcome, kei_span_id FROM actions"
    ).fetchall()
    assert [tuple(row) for row in rows] == [(scam.flag_id, "timeout", "done", "span-1")]


def test_the_action_log_holds_ids_not_text(tmp_path: Path) -> None:
    r = rig(tmp_path)
    flag = _flag(r.store, likely("scam"))
    run(r.runner.for_flag(flag))
    dumped = json.dumps([dict(row) for row in r.store.conn.execute("SELECT * FROM actions")])
    assert "synthetic test message" not in dumped


# --- The schema migration for "started" ----------------------------------------


def _old_shape_actions_db(path: Path, keep: tuple[int, ...]) -> None:
    """A version-5 database with actions 1..3, keeping only the given ids."""
    raw = sqlite3.connect(str(path))
    for script in MIGRATIONS[:5]:
        raw.executescript(f"BEGIN;\n{script}\nCOMMIT;")
    raw.execute("PRAGMA user_version = 5")
    for flag_id in (1, 2, 3):
        raw.execute(
            """INSERT INTO actions (flag_id, kind, category, guild_id, channel_id, message_id,
               user_id, duration_s, reason, outcome, at)
               VALUES (?, 'timeout', 'scam', ?, ?, 2, ?, 3600, 'scam likely (0.95)', 'done', ?)""",
            (flag_id, GUILD, CHANNEL, MEMBER, ts(NOW)),
        )
    for flag_id in (1, 2, 3):
        if flag_id not in keep:
            raw.execute("DELETE FROM actions WHERE action_id = ?", (flag_id,))
    raw.commit()
    raw.close()


def test_an_old_shape_database_migrates_and_keeps_its_actions(tmp_path: Path) -> None:
    path = tmp_path / "old.db"
    raw = sqlite3.connect(str(path))
    raw.row_factory = sqlite3.Row
    for script in MIGRATIONS[:5]:
        raw.executescript(f"BEGIN;\n{script}\nCOMMIT;")
    raw.execute("PRAGMA user_version = 5")
    raw.execute(
        """INSERT INTO actions (flag_id, kind, category, guild_id, channel_id, message_id,
           user_id, duration_s, reason, outcome, at)
           VALUES (1, 'timeout', 'scam', ?, ?, 2, ?, 3600, 'scam likely (0.95)', 'done', ?)""",
        (GUILD, CHANNEL, MEMBER, ts(NOW)),
    )
    raw.commit()
    # The old shape is exactly what this migration exists for: it rejects "started".
    with pytest.raises(sqlite3.IntegrityError):
        raw.execute(
            """INSERT INTO actions (flag_id, kind, category, guild_id, channel_id, message_id,
               user_id, duration_s, reason, outcome, at)
               VALUES (2, 'timeout', 'scam', ?, ?, 2, ?, 3600, 'scam likely (0.95)',
                       'started', ?)""",
            (GUILD, CHANNEL, MEMBER, ts(NOW)),
        )
    raw.close()

    conn = connect(path)
    row = conn.execute(
        "SELECT action_id, outcome, duration_s FROM actions WHERE flag_id = 1"
    ).fetchone()
    assert tuple(row) == (1, "done", 3600)
    log_ = ActionLog(conn)
    started = log_.start(replace(_timeout(), flag_id=2), NOW)
    assert started == 2  # ids keep counting after the rebuild
    with pytest.raises(sqlite3.IntegrityError):
        log_.start(replace(_timeout(), flag_id=2), NOW)  # one try per flag still holds


def test_the_migration_leaves_one_sequence_row_for_actions(tmp_path: Path) -> None:
    path = tmp_path / "old.db"
    _old_shape_actions_db(path, keep=(1, 2))  # action 3 was deleted: the counter is 3
    conn = connect(path)
    rows = conn.execute("SELECT name, seq FROM sqlite_sequence WHERE name = 'actions'").fetchall()
    assert [tuple(row) for row in rows] == [("actions", 3)]


def test_the_migration_keeps_the_id_counter_above_the_last_row(tmp_path: Path) -> None:
    path = tmp_path / "old.db"
    _old_shape_actions_db(path, keep=(1, 2))  # action 3 was deleted: counter 3, max id 2
    conn = connect(path)
    log_ = ActionLog(conn)
    started = log_.start(replace(_timeout(), flag_id=4), NOW)
    assert started == 4  # not 3: a deleted id is never reused (Undo buttons carry ids)

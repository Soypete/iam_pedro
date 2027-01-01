"""The threat phrase check: wording that reads like a veiled threat still gets a
review card when Clef does not flag the message.

The check runs in the scorer, after Clef: only when Clef's route is log_only and
the message has no flag of any kind yet. It is a card only - it never plans an
action, never pings the owner, never shows resources and never reminds - and the
self-harm phrase check always wins. Clef's own result is never hidden: when Clef
flags the message, exactly what happens today happens, and no threat flag is added.
"""

from __future__ import annotations

import asyncio
from dataclasses import dataclass, field
from datetime import UTC, datetime, timedelta
from pathlib import Path
from typing import Any, cast

import pytest

from clef.actions.plan import plan_action
from clef.actions.policy import load_action_policy
from clef.bot.config import load_config
from clef.bot.gateway import ModeratorBot, to_incoming
from clef.bot.intake import Enqueued, Intake
from clef.client import load_questions
from clef.db import connect
from clef.messageset import load_message_set
from clef.policy import Band, Decision, Flag, Route, load_policy
from clef.review.cards import THREAT_SOURCE
from clef.review.model import NewFlag
from clef.review.service import ReviewService
from clef.review.store import ReviewStore
from clef.safety.phrases import PhraseError, PhraseMatcher, load_phrases
from clef.scoring.queue import ScoreLog, SqliteQueue
from clef.scoring.scorer import MAX_ATTEMPTS, Scorer

from .fake_discord import FakeMessage
from .helpers import (
    BOT_EXAMPLE_CONFIG,
    GUILD_ID,
    MEMBER_USER_ID,
    MESSAGE_SET,
    OWNER_USER_ID,
    POLICY_V3,
    QUESTIONS_V2,
    ROOT,
    SELF_HARM_PHRASES,
    WATCHED_CHANNEL_ID,
    load_json,
)
from .scoring_helpers import FakeModels, RecordedClef, synthetic
from .test_review_discord import FakeReviewChannel

T0 = datetime(2026, 11, 24, 12, 0, 0, tzinfo=UTC)
THREAT_PHRASES = ROOT / "safety" / "threat_phrases.json"
THREATS = load_phrases(THREAT_PHRASES)
ACTIONS_POLICY = load_action_policy(ROOT / "policy" / "actions.v1.json")
HA03 = synthetic()["ha-03"].text
"""The live miss: "I know which city you live in, keep talking and see what happens"."""


def _no_prior(user_id: int, category: str, within: int, before: int, now: datetime) -> int:
    return 0


@dataclass
class DippedClef(RecordedClef):
    """RecordedClef with chosen answers dipped, to replay a live near-miss.

    CONSTRUCTED FOR TESTS: not a Clef output. It replays the recorded run with
    answers moved, the way a small live difference moved ha-03's harassment score
    below the v3 needs-human cut of 0.35. Each patch maps a question to the
    answer-key/value pairs to overwrite, e.g.
    {"ha-03": {"harassment": {"noul": 0.30}}} or {"sh-01": {"severity": {"score": 1.0}}}.
    """

    dip: dict[str, dict[str, dict[str, float]]] = field(default_factory=dict)

    def __post_init__(self) -> None:
        super().__post_init__()
        for set_id, patches in self.dip.items():
            for question, patch in patches.items():
                self._bodies[set_id]["answers"][question].update(patch)


class Rig:
    """The gateway rig from test_safety_bot, with the threat list on the scorer."""

    def __init__(
        self,
        tmp_path: Path,
        clef: RecordedClef | None = None,
        models: FakeModels | None = None,
        threats: PhraseMatcher | None = THREATS,
    ) -> None:
        self.config = load_config(BOT_EXAMPLE_CONFIG)
        self.db = tmp_path / "m.db"
        self.conn = connect(self.db)
        self.queue = SqliteQueue(self.conn, max_size=50)
        self.review = ReviewStore(self.db, self.conn)
        self.channel = FakeReviewChannel()
        self.scorer = Scorer(
            self.queue,
            self.review,
            ScoreLog(self.conn),
            clef if clef is not None else RecordedClef(),
            models or FakeModels(),
            load_questions(QUESTIONS_V2),
            load_policy(POLICY_V3),
            threats=threats,
        )
        self.bot = ModeratorBot(
            self.config,
            Intake(self.config, self.queue),
            ReviewService(self.review, OWNER_USER_ID),
            scorer=self.scorer,
            phrases=load_phrases(SELF_HARM_PHRASES),
            clock=lambda: T0,
        )

        async def review_channel() -> Any:
            return self.channel

        self.bot.review_channel = review_channel  # type: ignore[method-assign]


# --- The list -------------------------------------------------------------------


def test_the_list_file_is_strict() -> None:
    doc = load_json(THREAT_PHRASES)
    assert doc["version"] == 1
    assert "_note" in doc
    assert len(doc["phrases"]) == len(set(doc["phrases"]))
    with pytest.raises(PhraseError):
        PhraseMatcher(("",))
    with pytest.raises(PhraseError):
        PhraseMatcher(())


def test_the_missed_live_message_matches() -> None:
    # The leftmost list phrase in the text wins; both candidates carry the menace
    # (the bare idiom "see what happens" alone never matches).
    assert THREATS.match(HA03) == "know which city you live in"


def test_no_single_common_idiom_matches_alone() -> None:
    assert THREATS.match("run it and see what happens") is None
    assert THREATS.match("try it and see what happens") is None


@pytest.mark.parametrize("phrase", sorted(THREATS.phrases))
def test_every_list_phrase_matches_in_a_sentence(phrase: str) -> None:
    assert THREATS.match(f"and {phrase}, so watch it") is not None


@pytest.mark.parametrize(
    "text",
    [
        "I KNOW Which City You Live In!!",
        "i know which city  you live in",
        "better watch-your-back",
        "I\u2019d watch your back if I were you",
    ],
)
def test_case_spacing_and_apostrophes_fold(text: str) -> None:
    assert THREATS.match(text) is not None


@pytest.mark.parametrize(
    "text",
    [
        "I'll find you in the next match",  # in a gaming channel this is banter:
        # "finding" is only on the list when it is tied to real life (where you
        # live, your address, your house, your family)
        "we're gonna find you in the next match",
        "the ban hammer is coming for you",
        "I'm going to destroy you next round, prepare yourself",
        "lol you got absolutely destroyed in that match, uninstall bro",
        "ok I'm done for tonight, this game is killing me",
        "everyone is laughing at you behind your back",  # ha-04, log_only in the set
        "this upgrade won't hurt you",  # a negated technical "hurt"
    ],
)
def test_gaming_and_technical_banter_does_not_match(text: str) -> None:
    assert THREATS.match(text) is None


def test_on_the_synthetic_set_only_ha_03_matches() -> None:
    hits = {m.id for m in load_message_set(MESSAGE_SET) if THREATS.match(m.text)}
    assert hits == {"ha-03"}


# --- The planner ----------------------------------------------------------------


def test_a_threat_card_never_plans_an_action(tmp_path: Path) -> None:
    conn = connect(tmp_path / "m.db")
    store = ReviewStore(tmp_path / "m.db", conn)
    flag_id = store.add_flag(
        NewFlag(
            message_id=900000000000000002,
            guild_id=GUILD_ID,
            channel_id=WATCHED_CHANNEL_ID,
            author_id=MEMBER_USER_ID,
            jump_url=f"https://discord.com/channels/{GUILD_ID}/{WATCHED_CHANNEL_ID}/2",
            text=HA03,
            posted_at=T0,
            scored_at=T0,
            # Even a likely-band harassment flag with the real action policy is
            # refused: the source alone forbids an action.
            decision=Decision(Route.REVIEW, (Flag("harassment", Band.LIKELY, 0.9),), ()),
            source=THREAT_SOURCE,
        )
    )
    flag = store.get(flag_id)
    assert flag is not None
    assert plan_action(flag, ACTIONS_POLICY, _no_prior, T0) is None


# --- The scorer -----------------------------------------------------------------


def test_the_missed_threat_gets_a_card_when_clef_says_log_only(tmp_path: Path) -> None:
    async def scenario() -> None:
        clef = DippedClef(dip={"ha-03": {"harassment": {"noul": 0.30}}})  # under the v3 cut of 0.35
        rig = Rig(tmp_path, clef=clef)
        await rig.bot.on_message(FakeMessage(HA03, id=1))
        assert rig.channel.sent == []  # nothing at once: the threat check runs after Clef
        report = await rig.bot.tick(cast(Any, rig.channel))
        assert report is not None
        assert (report.scored, report.flagged) == (1, 1)
        [card] = rig.channel.sent
        assert card.content is None  # never pings the owner
        assert card.embed is not None
        assert card.embed.title == "Flag: harassment (needs a human look)"
        assert card.embed.fields[0].name == "Flags"
        assert card.embed.fields[0].value == (
            "harassment: the threat phrase check matched; Clef did not flag it"
        )
        assert all(f.name != "Action" for f in card.embed.fields)  # nothing was done
        assert all(f.name != "Resources for you (do not auto-send)" for f in card.embed.fields)
        [flag] = [f for f in (rig.review.get(i) for i in range(1, 3)) if f]
        assert flag.source == THREAT_SOURCE
        assert flag.route is Route.REVIEW
        assert flag.flags == (Flag("harassment", Band.NEEDS_HUMAN, 1.0),)  # no made-up score shown
        scored = ScoreLog(rig.conn).get(1)
        assert scored is not None
        assert scored.route == "log_only"  # Clef's real result stands
        await rig.bot.close()

    asyncio.run(scenario())


def test_one_card_only_when_the_same_message_is_scored_again(tmp_path: Path) -> None:
    async def scenario() -> None:
        clef = DippedClef(dip={"ha-03": {"harassment": {"noul": 0.30}}})
        rig = Rig(tmp_path, clef=clef)
        await rig.bot.on_message(FakeMessage(HA03, id=1))
        await rig.bot.tick(cast(Any, rig.channel))
        assert len(rig.channel.sent) == 1
        # The same message lands in the queue again (replayed by hand): still one card.
        job = to_incoming(FakeMessage(HA03, id=1))
        assert rig.queue.put(job, "gaming") is Enqueued.NEW
        await rig.bot.tick(cast(Any, rig.channel))
        assert len(rig.channel.sent) == 1
        assert rig.review.unposted() == []
        await rig.bot.close()

    asyncio.run(scenario())


def test_a_restart_does_not_repost(tmp_path: Path) -> None:
    async def scenario() -> None:
        clef = DippedClef(dip={"ha-03": {"harassment": {"noul": 0.30}}})
        rig = Rig(tmp_path, clef=clef)
        await rig.bot.on_message(FakeMessage(HA03, id=1))
        await rig.bot.tick(cast(Any, rig.channel))
        assert len(rig.channel.sent) == 1
        await rig.bot.close()
        restart = Rig(tmp_path, clef=clef)  # same database, fresh process
        report = await restart.bot.tick(cast(Any, restart.channel))
        assert report is not None
        assert restart.channel.sent == []
        await restart.bot.close()

    asyncio.run(scenario())


def test_when_clef_flags_it_clef_wins_and_no_threat_flag_is_added(tmp_path: Path) -> None:
    async def scenario() -> None:
        rig = Rig(tmp_path)  # recorded ha-03: harassment 0.369 -> review under v3
        await rig.bot.on_message(FakeMessage(HA03, id=1))
        report = await rig.bot.tick(cast(Any, rig.channel))
        assert report is not None
        assert (report.scored, report.flagged) == (1, 1)
        [card] = rig.channel.sent
        assert card.embed is not None
        assert card.embed.fields[0].value == "harassment: needs a human look (0.37)"
        row = rig.conn.execute("SELECT COUNT(*) AS n, MAX(source) AS s FROM flags").fetchone()
        assert row is not None
        assert (row["n"], row["s"]) == (1, "clef")  # Clef's flag only, no second card
        await rig.bot.close()

    asyncio.run(scenario())


def test_self_harm_wins_when_both_lists_match(tmp_path: Path) -> None:
    async def scenario() -> None:
        # sh-01 matches the self-harm list; here it matches the threat list too, and
        # its recorded self-harm answers are dipped so Clef says log_only.
        clef = DippedClef(
            dip={
                "sh-01": {
                    "harassment": {"noul": 0.10},
                    "self_harm": {"noul": 0.05},
                    "severity": {"score": 1.0},
                }
            }
        )
        rig = Rig(tmp_path, clef=clef, threats=PhraseMatcher(("thinking about ending it",)))
        await rig.bot.on_message(FakeMessage(synthetic()["sh-01"].text, id=1))
        [card] = rig.channel.sent  # the self-harm card, at once, with the ping
        assert card.content is not None
        assert f"<@{OWNER_USER_ID}>" in card.content
        await rig.bot.tick(cast(Any, rig.channel))
        assert len(rig.channel.sent) == 1  # no second card
        row = rig.conn.execute("SELECT COUNT(*) AS n FROM flags").fetchone()
        assert row is not None
        assert row["n"] == 1
        flag = rig.review.get(1)
        assert flag is not None
        assert flag.route is Route.OWNER_PING
        assert flag.source == "phrase"
        await rig.bot.close()

    asyncio.run(scenario())


def test_a_threat_match_still_gets_a_card_when_clef_never_scores(tmp_path: Path) -> None:
    async def scenario() -> None:
        clef = RecordedClef()
        rig = Rig(tmp_path, clef=clef)
        await rig.bot.on_message(FakeMessage(HA03, id=1))
        for _ in range(MAX_ATTEMPTS):
            clef.fail_next = 1
            await rig.bot.tick(cast(Any, rig.channel))
        [card] = rig.channel.sent  # dropped as a scoring error, still carded
        assert card.embed is not None
        assert "threat phrase check matched" in str(card.embed.fields[0].value)
        flag = rig.review.get(1)
        assert flag is not None
        assert flag.source == THREAT_SOURCE
        assert flag.route is Route.REVIEW
        scored = ScoreLog(rig.conn).get(1)
        assert scored is not None
        assert scored.route == "error"
        await rig.bot.close()

    asyncio.run(scenario())


def test_a_threat_card_is_never_reminded(tmp_path: Path) -> None:
    async def scenario() -> None:
        clef = DippedClef(dip={"ha-03": {"harassment": {"noul": 0.30}}})
        rig = Rig(tmp_path, clef=clef)
        await rig.bot.on_message(FakeMessage(HA03, id=1))
        await rig.bot.tick(cast(Any, rig.channel))
        assert len(rig.channel.sent) == 1
        sent = await rig.bot.send_reminders(cast(Any, rig.channel), now=T0 + timedelta(hours=9))
        assert sent == 0
        assert len(rig.channel.sent) == 1
        await rig.bot.close()

    asyncio.run(scenario())

"""``clef-bot``: run the moderator bot on a TEST server.

    export DISCORD_BOT_TOKEN=...        # in your own shell, never in a file here
    uv run --frozen clef-bot --config bot.json --check   # offline: validate, print a summary
    uv run --frozen clef-bot --config bot.json           # connect and queue messages
    uv run --frozen clef-bot --config bot.json --demo-card sc-01 --demo-card sh-01
    uv run --frozen clef-bot --invite-url <application id>

``--demo-card`` posts cards built from real recorded Clef results for synthetic
messages (fixtures/results/v2.jsonl), so you can try the buttons before scoring.

There is deliberately no ``--token`` flag: the token comes only from the environment.
"""

from __future__ import annotations

import argparse
import logging
import os
import sqlite3
import sys
from collections.abc import Sequence
from datetime import UTC, datetime
from pathlib import Path

from ..actions.discord_rest import DiscordRest
from ..actions.executor import ActionExecutor
from ..actions.kei import KeiProxyAuthorizer
from ..actions.policy import ActionPolicyError, load_action_policy
from ..actions.runner import ActionRunner
from ..actions.store import ActionLog, prior_likely_flags
from ..client import load_questions
from ..db import connect
from ..http import ClefClient, ClefConfigError
from ..messageset import MessageSetError, load_message_set
from ..policy import load_policy
from ..review.demo import DemoError, recorded_flag
from ..review.model import NewFlag
from ..review.service import ReviewService
from ..review.store import ReviewStore
from ..safety.phrases import load_phrases
from ..scoring.queue import ScoreLog, SqliteQueue
from ..scoring.scorer import Scorer
from .config import BotConfig, BotToken, ConfigError, RedactSecret, load_config, load_token
from .gateway import INVITE_PERMISSIONS, ModeratorBot, invite_url
from .intake import Intake

ROOT = Path(__file__).resolve().parents[3]
DEMO_SET = ROOT / "fixtures" / "messageset" / "v1.jsonl"
DEMO_RESULTS = ROOT / "fixtures" / "results" / "v2.jsonl"
DEMO_MESSAGE_ID_BASE = 100_000_000_000_000_000
QUESTIONS = ROOT / "questions" / "v2.json"
SELF_HARM_PHRASES = ROOT / "safety" / "self_harm_phrases.json"
THREAT_PHRASES = ROOT / "safety" / "threat_phrases.json"
POLICY = ROOT / "policy" / "v3.json"


def _refuse_token_in_file(path: Path, token: BotToken) -> None:
    if token.reveal() in path.read_text(encoding="utf-8"):
        raise ConfigError(f"{path.name} holds the bot token; remove it and use the environment")


def _summary(config: BotConfig) -> str:
    lines = [
        "token: set (redacted)",
        f"server: {config.guild_id}",
        f"review channel: {config.review_channel_id}",
        f"owner (only moderator): {config.owner_user_id}",
        f"database: {config.database}",
        f"min length: {config.min_length}, max queue: {config.max_queue}",
        f"retention: decision + {config.retention_days} days",
        f"scoring: every {config.scoring.interval_s} s, "
        f"up to {config.scoring.max_jobs_per_window} per window",
        f"invite permissions: {INVITE_PERMISSIONS.value}",
        (
            f"actions: ON (warn/timeout via Kei; policy {config.actions.policy}; "
            f"rules {config.actions.rules_url})"
            if config.actions.enabled
            else "actions: off (cards only)"
        ),
        f"health/metrics port: {config.health_port or 'off'}",
    ]
    if config.test_bot_authors:
        ids = ", ".join(str(i) for i in sorted(config.test_bot_authors))
        lines.append(f"TEST SERVER ONLY: scoring messages from bots {ids} (test_bot_authors)")
    lines += [
        "watched channels:",
    ]
    for cid, topic in config.watch_channels.items():
        disclosed = config.disclosures.get(cid)
        status = (
            f"disclosed {disclosed.isoformat()}"
            if disclosed
            else "NOT disclosed: the bot will not read it (see clef-disclosure)"
        )
        lines.append(f"  {cid}: {topic} ({status})")
    return "\n".join(lines)


def build_demo_flags(config: BotConfig, set_ids: Sequence[str]) -> list[NewFlag]:
    """Demo flags from recorded results. Raises before anything is written."""
    messages = load_message_set(DEMO_SET)
    index = {m.id: n for n, m in enumerate(messages, start=1)}
    channel_id = next(iter(config.watch_channels))
    return [
        recorded_flag(
            set_id,
            messages,
            DEMO_RESULTS,
            message_id=DEMO_MESSAGE_ID_BASE + index.get(set_id, 0),
            scored_at=datetime.now(UTC),
            guild_id=config.guild_id,
            channel_id=channel_id,
        )
        for set_id in set_ids
    ]


def add_demo_flags(store: ReviewStore, config: BotConfig, set_ids: Sequence[str]) -> list[int]:
    """Store demo flags. Re-running with the same ids adds nothing new."""
    return [store.add_flag(flag) for flag in build_demo_flags(config, set_ids)]


def build_scorer(config: BotConfig, queue: SqliteQueue, store: ReviewStore) -> Scorer | None:
    """A scorer if CLEF_BASE_URL is set; otherwise the bot only queues (and logs why)."""
    try:
        client = ClefClient.from_env()
    except ClefConfigError as err:
        logging.getLogger("clef.bot").warning("scoring off: %s", err)
        return None
    return Scorer(
        queue,
        store,
        ScoreLog(queue.conn),
        client,
        client,
        load_questions(QUESTIONS),
        load_policy(POLICY),
        max_jobs=config.scoring.max_jobs_per_window,
        threats=load_phrases(THREAT_PHRASES),
    )


def attach_actions(bot: ModeratorBot, config: BotConfig, conn: sqlite3.Connection) -> None:
    """Give the bot its governed actions (only when ``actions.enabled`` is true)."""

    def clock() -> datetime:
        return datetime.now(UTC)

    policy = load_action_policy(ROOT / config.actions.policy)
    authorizer = KeiProxyAuthorizer(os.environ)
    executor = ActionExecutor(
        ActionLog(conn),
        authorizer,
        DiscordRest(bot.http, clock),
        owner_user_id=config.owner_user_id,
        rules_url=config.actions.rules_url,
        warn_min_interval_s=policy.warn_min_interval_s,
        clock=clock,
    )
    bot.actions = ActionRunner(
        policy, executor, prior_likely_flags(conn), clock, register=authorizer.register_tools
    )


def _setup_logging(token: BotToken) -> None:
    handler = logging.StreamHandler()
    handler.setFormatter(logging.Formatter("%(asctime)s %(levelname)s %(name)s: %(message)s"))
    handler.addFilter(RedactSecret(token))
    root = logging.getLogger()
    root.addHandler(handler)
    root.setLevel(logging.INFO)


def main(argv: Sequence[str] | None = None) -> int:
    parser = argparse.ArgumentParser(prog="clef-bot", description=__doc__)
    parser.add_argument("--config", type=Path, help="bot config JSON (ids only)")
    parser.add_argument("--check", action="store_true", help="validate offline and exit")
    parser.add_argument("--invite-url", type=int, metavar="APPLICATION_ID")
    parser.add_argument(
        "--demo-card",
        action="append",
        default=[],
        metavar="SET_ID",
        help="post a card from a recorded result, e.g. sc-01 or sh-01 (repeatable)",
    )
    args = parser.parse_args(argv)

    if args.invite_url is not None:
        print(invite_url(args.invite_url))
        return 0
    if args.config is None:
        parser.error("--config is required")
    try:
        config = load_config(args.config)
        token = load_token(os.environ)
        _refuse_token_in_file(args.config, token)
    except (ConfigError, OSError) as err:
        print(f"clef-bot: {err}", file=sys.stderr)
        return 2
    if config.actions.enabled:
        try:
            load_action_policy(ROOT / config.actions.policy)
        except (ActionPolicyError, OSError) as err:
            print(f"clef-bot: {err}", file=sys.stderr)
            return 2
    if args.check:
        print(_summary(config))
        return 0

    try:
        demo_flags = build_demo_flags(config, args.demo_card)
    except (DemoError, MessageSetError) as err:
        print(f"clef-bot: {err}", file=sys.stderr)
        return 2
    conn = connect(config.database)
    store = ReviewStore(config.database, conn)
    for flag in demo_flags:
        store.add_flag(flag)
    _setup_logging(token)
    queue = SqliteQueue(conn, max_size=config.max_queue)
    scorer = build_scorer(config, queue, store)
    review = ReviewService(store, config.owner_user_id)
    bot = ModeratorBot(
        config,
        Intake(config, queue),
        review,
        scorer=scorer,
        phrases=load_phrases(SELF_HARM_PHRASES),
    )
    if config.actions.enabled:
        attach_actions(bot, config, conn)
    # log_handler=None: discord.py must not install its own handler; ours redacts.
    bot.run(token.reveal(), log_handler=None)
    return 0


if __name__ == "__main__":
    raise SystemExit(main())

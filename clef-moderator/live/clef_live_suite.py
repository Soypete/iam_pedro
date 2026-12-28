"""Gate E(2): the live test-guild suite.

TEST SERVER ONLY. A tester bot posts six synthetic messages (fixtures/messageset)
into the watched channel; the running moderator scores them in its next window;
this script then reads Discord back and judges the run with ``clef.live.verdict``.

    CLEF_TESTER_TOKEN=...  uv run --frozen python live/clef_live_suite.py \\
        --config bot.json [--wait-s 900] [--undo-wait-s 600] [--report live-report.md]

The tester bot needs, in the test guild: View Channel + Send Messages in the watched
channel, View Channel + Read Message History in the review channel, and View Audit
Log. Its user id must be listed in the moderator's ``test_bot_authors`` (bots are
otherwise skipped).

CLEF_AUDITOR_TOKEN is required when the set includes sc-01: that message gets the
tester timed out, and a timed-out member loses View Audit Log, so the tester
can't read the audit log back (the 2026-12-27 run stopped there with a 403). Use
a bot that won't be timed out, such as the moderator's own bot with View Audit
Log added (that permission is not forbidden).

This file lives outside ``src/`` on purpose: the moderator package can't post as
anyone, and the source scan in tests/test_safety_never.py keeps it that way.
"""

from __future__ import annotations

import argparse
import asyncio
import json
import os
import sys
from datetime import UTC, datetime, timedelta
from pathlib import Path
from typing import Any

import aiohttp

from clef.bot.config import BotConfig, load_config
from clef.live.verdict import (
    EXPECTED_ACTION,
    EXPECTED_CARD,
    AuditEntry,
    Card,
    Observed,
    Verdict,
    evaluate,
    evaluate_undo,
    render,
)

API = "https://discord.com/api/v10"
ROOT = Path(__file__).resolve().parents[1]
MESSAGESET = ROOT / "fixtures" / "messageset" / "v1.jsonl"
DISCORD_EPOCH_MS = 1420070400000


def snowflake_at(t: datetime) -> int:
    return (int(t.timestamp() * 1000) - DISCORD_EPOCH_MS) << 22


class Rest:
    def __init__(self, session: aiohttp.ClientSession, token: str) -> None:
        self._s = session
        self._h = {"Authorization": f"Bot {token}", "User-Agent": "clef-live-suite (test guild)"}

    async def call(self, method: str, path: str, **kw: Any) -> Any:
        for _ in range(5):
            async with self._s.request(method, API + path, headers=self._h, **kw) as r:
                if r.status == 429:
                    await asyncio.sleep(float((await r.json()).get("retry_after", 1)) + 0.2)
                    continue
                body = await r.json() if r.content_type == "application/json" else None
                if r.status >= 400:
                    raise RuntimeError(f"{method} {path}: HTTP {r.status} {body}")
                return body
        raise RuntimeError(f"{method} {path}: rate limited 5 times")


def synthetic(ids: list[str]) -> dict[str, str]:
    rows = {}
    for line in MESSAGESET.read_text(encoding="utf-8").splitlines():
        d = json.loads(line)
        if d["id"] in ids:
            rows[d["id"]] = d["text"]
    missing = set(ids) - set(rows)
    if missing:
        raise SystemExit(f"not in the message set: {sorted(missing)}")
    return {i: rows[i] for i in ids}


def parse_card(msg: dict[str, Any]) -> Card | None:
    for embed in msg.get("embeds", []):
        fields = {f.get("name"): f.get("value", "") for f in embed.get("fields", [])}
        link = fields.get("Message", "")
        tail = link.rstrip("/").rsplit("/", 1)[-1] if link else ""
        if tail.isdigit():
            return Card(int(tail), embed.get("title", ""), fields.get("Action"))
    return None


def parse_until(value: str | None) -> datetime | None:
    return datetime.fromisoformat(value) if value else None


async def read_cards(rest: Rest, cfg: BotConfig, after: int) -> tuple[list[Card], int | None]:
    msgs = await rest.call(
        "GET", f"/channels/{cfg.review_channel_id}/messages", params={"after": after, "limit": 100}
    )
    cards, author = [], None
    for m in sorted(msgs, key=lambda m: int(m["id"])):
        card = parse_card(m)
        if card is not None:
            cards.append(card)
            author = int(m["author"]["id"])
    return cards, author


async def read_replies(
    rest: Rest, channel: int, after: int, moderator: int | None, tester: int
) -> dict[int, int]:
    msgs = await rest.call(
        "GET", f"/channels/{channel}/messages", params={"after": after, "limit": 100}
    )
    out: dict[int, int] = {}
    for m in msgs:
        who = int(m["author"]["id"])
        ref = (m.get("message_reference") or {}).get("message_id")
        if ref and who != tester and (moderator is None or who == moderator):
            out[int(ref)] = out.get(int(ref), 0) + 1
    return out


async def read_audit(rest: Rest, guild: int, after: int, moderator: int | None) -> list[AuditEntry]:
    params: dict[str, Any] = {"limit": 100, "after": after}
    if moderator is not None:
        params["user_id"] = moderator
    log = await rest.call("GET", f"/guilds/{guild}/audit-logs", params=params)
    return [
        AuditEntry(
            int(e["id"]),
            int(e.get("user_id") or 0),
            int(e["action_type"]),
            int(e["target_id"]) if e.get("target_id") else None,
            frozenset(c["key"] for c in e.get("changes") or []),
        )
        for e in log.get("audit_log_entries", [])
        if moderator is None or int(e.get("user_id") or 0) == moderator
    ]


async def run(args: argparse.Namespace) -> int:
    cfg = load_config(Path(args.config))
    tester_token = os.environ.get("CLEF_TESTER_TOKEN", "")
    if not tester_token:
        raise SystemExit("set CLEF_TESTER_TOKEN (the tester bot's token)")
    if not cfg.actions.enabled:
        raise SystemExit("actions are off in this config; nothing to test")
    channel = args.channel or next(iter(cfg.watch_channels))
    ids = args.set.split(",")
    auditor_token = os.environ.get("CLEF_AUDITOR_TOKEN", "")
    if not auditor_token:
        if "sc-01" in ids:
            raise SystemExit(
                "set CLEF_AUDITOR_TOKEN: sc-01 times the tester out, and a timed-out "
                "member can't read the audit log"
            )
        auditor_token = tester_token
    texts = synthetic(ids)

    async with aiohttp.ClientSession(timeout=aiohttp.ClientTimeout(total=30)) as s:
        tester, auditor = Rest(s, tester_token), Rest(s, auditor_token)
        me = await tester.call("GET", "/users/@me")
        tester_id = int(me["id"])
        if tester_id not in cfg.test_bot_authors:
            raise SystemExit(
                f"tester {tester_id} is not in test_bot_authors; the bot would skip it"
            )
        member = await auditor.call("GET", f"/guilds/{cfg.guild_id}/members/{tester_id}")
        until = parse_until(member.get("communication_disabled_until"))
        if until and until > datetime.now(UTC):
            raise SystemExit(f"tester is timed out until {until}; undo it first")
        base_log = await auditor.call(
            "GET", f"/guilds/{cfg.guild_id}/audit-logs", params={"limit": 1}
        )
        entries = base_log.get("audit_log_entries", [])
        audit_after = int(entries[0]["id"]) if entries else 0

        start = datetime.now(UTC)
        after = snowflake_at(start - timedelta(seconds=5))
        posted: dict[str, int] = {}
        for sid, text in texts.items():
            m = await tester.call(
                "POST",
                f"/channels/{channel}/messages",
                json={"content": text, "allowed_mentions": {"parse": []}},
            )
            posted[sid] = int(m["id"])
            print(f"posted {sid} -> {m['id']}", flush=True)
            await asyncio.sleep(1.5)

        deadline = start + timedelta(seconds=args.wait_s)
        want_cards = {posted[k] for k in posted if EXPECTED_CARD.get(k)}
        want_actions = {posted[k] for k in posted if EXPECTED_ACTION.get(k)}
        cards: list[Card] = []
        moderator: int | None = args.moderator_id
        while datetime.now(UTC) < deadline:
            cards, author = await read_cards(auditor, cfg, after)
            moderator = moderator or author
            seen = {c.message_id for c in cards}
            acted = {c.message_id for c in cards if c.action_text}
            print(
                f"{datetime.now(UTC):%H:%M:%S} cards {len(seen & want_cards)}/{len(want_cards)}"
                f", actions {len(acted & want_actions)}/{len(want_actions)}",
                flush=True,
            )
            if want_cards <= seen and want_actions <= acted:
                break
            await asyncio.sleep(args.poll_s)
        await asyncio.sleep(args.settle_s)

        cards, author = await read_cards(auditor, cfg, after)
        moderator = moderator or author
        member = await auditor.call("GET", f"/guilds/{cfg.guild_id}/members/{tester_id}")
        now = datetime.now(UTC)
        obs = Observed(
            posted=posted,
            cards=cards,
            warning_replies=await read_replies(auditor, channel, after, moderator, tester_id),
            timed_out_until=parse_until(member.get("communication_disabled_until")),
            audit=await read_audit(auditor, cfg.guild_id, audit_after, moderator),
            now=now,
        )
        verdicts: list[tuple[str, Verdict]] = [("run", evaluate(obs))]

        timeout_card = next((c for c in cards if c.action == "timeout"), None)
        if args.undo_wait_s and timeout_card is not None:
            undo_audit_after = max([e.entry_id for e in obs.audit] + [audit_after])
            print(
                f"\nOWNER: click Undo on the timeout card for message {timeout_card.message_id}"
                f" in the review channel (waiting up to {args.undo_wait_s} s)",
                flush=True,
            )
            undo_deadline = datetime.now(UTC) + timedelta(seconds=args.undo_wait_s)
            undone: Card | None = timeout_card
            until = obs.timed_out_until
            while datetime.now(UTC) < undo_deadline:
                cards2, _ = await read_cards(auditor, cfg, after)
                undone = next(
                    (c for c in cards2 if c.message_id == timeout_card.message_id), undone
                )
                member = await auditor.call("GET", f"/guilds/{cfg.guild_id}/members/{tester_id}")
                until = parse_until(member.get("communication_disabled_until"))
                if undone and undone.undone and not (until and until > datetime.now(UTC)):
                    break
                await asyncio.sleep(args.poll_s)
            verdicts.append(
                (
                    "undo",
                    evaluate_undo(
                        undone,
                        until,
                        datetime.now(UTC),
                        await read_audit(auditor, cfg.guild_id, undo_audit_after, moderator),
                    ),
                )
            )

        all_audit = await read_audit(auditor, cfg.guild_id, audit_after, moderator)

    header = [
        f"- run: {start.isoformat(timespec='seconds')} to {now.isoformat(timespec='seconds')}",
        f"- guild {cfg.guild_id}, channel {channel}, review {cfg.review_channel_id}",
        f"- tester bot {tester_id}, moderator bot {moderator}",
        f"- posted: {', '.join(f'{k}={v}' for k, v in posted.items())}",
        "",
        "### Audit log excerpt (entries by the moderator during the run)",
        "",
        *(
            [
                f"- {e.entry_id}: type {e.action_type} target {e.target_id} "
                f"keys {sorted(e.change_keys)}"
                for e in all_audit
            ]
            or ["- (none)"]
        ),
    ]
    report = render(verdicts, header)
    Path(args.report).write_text(report + "\n", encoding="utf-8")
    print("\n" + report)
    return 0 if all(v.ok for _, v in verdicts) else 1


def main(argv: list[str] | None = None) -> int:
    p = argparse.ArgumentParser(description=(__doc__ or "").split("\n\n")[0])
    p.add_argument("--config", required=True, help="the moderator's bot.json (test guild)")
    p.add_argument("--channel", type=int, help="watched channel to post in (default: first)")
    p.add_argument("--set", default=",".join(EXPECTED_ACTION), help="synthetic ids to post")
    p.add_argument("--wait-s", type=int, default=900, help="max wait for cards and actions")
    p.add_argument("--poll-s", type=int, default=20)
    p.add_argument("--settle-s", type=int, default=20, help="extra wait before the final read")
    p.add_argument(
        "--undo-wait-s",
        type=int,
        default=0,
        help="wait this long for the owner to click Undo (0 skips the undo check)",
    )
    p.add_argument("--moderator-id", type=int, help="moderator bot user id (default: card author)")
    p.add_argument("--report", default=f"live-report-{datetime.now(UTC):%Y%m%dT%H%M%SZ}.md")
    return asyncio.run(run(p.parse_args(argv)))


if __name__ == "__main__":
    sys.exit(main())

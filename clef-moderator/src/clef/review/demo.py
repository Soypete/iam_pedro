"""Demo flags from real recorded Clef results, so a test server shows cards before scoring.

``fixtures/results/v2.jsonl`` holds what Clef answered for each synthetic message
(ids, routes, flags; no text). The text comes from the synthetic set itself.
"""

from __future__ import annotations

import json
from collections.abc import Sequence
from datetime import UTC, datetime
from pathlib import Path

from ..messageset import LabelledMessage
from ..policy import SELF_HARM_RESOURCES, Band, Decision, Flag, Route
from .model import NewFlag

DEMO_POSTED_AT = datetime(2026, 11, 23, 12, 0, 0, tzinfo=UTC)
PLACEHOLDER_GUILD = 111111111111111111
PLACEHOLDER_CHANNEL = 222222222222222222
PLACEHOLDER_AUTHOR = 555555555555555555


class DemoError(ValueError):
    """A demo id that isn't in the set or the recorded results, or isn't a flag."""


def _recorded_decision(set_id: str, results: Path) -> Decision:
    for line in results.read_text(encoding="utf-8").splitlines():
        row = json.loads(line)
        if row.get("kind") == "result" and row.get("id") == set_id:
            if "route" not in row:
                raise DemoError(f"{set_id}: the recorded run has an error for it")
            route = Route(row["route"])
            flags = tuple(
                Flag(f["category"], Band(f["band"]), float(f["value"])) for f in row["flags"]
            )
            resources = SELF_HARM_RESOURCES if route is Route.OWNER_PING else ()
            return Decision(route, flags, resources)
    raise DemoError(f"{set_id}: not in {results.name}")


def recorded_flag(
    set_id: str,
    messages: Sequence[LabelledMessage],
    results: Path,
    *,
    message_id: int,
    scored_at: datetime,
    guild_id: int = PLACEHOLDER_GUILD,
    channel_id: int = PLACEHOLDER_CHANNEL,
    author_id: int = PLACEHOLDER_AUTHOR,
) -> NewFlag:
    by_id = {m.id: m for m in messages}
    if set_id not in by_id:
        raise DemoError(f"{set_id}: not in the synthetic set")
    decision = _recorded_decision(set_id, results)
    if decision.route is Route.LOG_ONLY:
        raise DemoError(f"{set_id}: Clef did not flag it (log_only); pick a flagged id")
    return NewFlag(
        message_id=message_id,
        guild_id=guild_id,
        channel_id=channel_id,
        author_id=author_id,
        jump_url=f"https://discord.com/channels/{guild_id}/{channel_id}/{message_id}",
        text=by_id[set_id].text,
        posted_at=DEMO_POSTED_AT,
        scored_at=scored_at,
        decision=decision,
        source="demo",
    )

"""Flags built from the real recorded v2 results (fixtures/results/v2.jsonl)."""

from __future__ import annotations

from datetime import UTC, datetime
from pathlib import Path

from clef.messageset import load_message_set
from clef.review.demo import recorded_flag
from clef.review.model import NewFlag
from clef.review.store import ReviewStore

from .helpers import MESSAGE_SET, RESULTS_V2

SCORED_AT = datetime(2026, 11, 23, 13, 0, 0, tzinfo=UTC)
NOW = datetime(2026, 11, 23, 14, 0, 0, tzinfo=UTC)


def flag_for(set_id: str, message_id: int = 900000000000000001) -> NewFlag:
    return recorded_flag(
        set_id,
        load_message_set(MESSAGE_SET),
        RESULTS_V2,
        message_id=message_id,
        scored_at=SCORED_AT,
    )


def open_store(tmp_path: Path) -> ReviewStore:
    return ReviewStore(tmp_path / "moderator.db")

"""Chapter 7: one outbox; it only posts in the review channel and only mentions the owner."""

from __future__ import annotations

import asyncio
from dataclasses import replace
from pathlib import Path
from typing import Any, cast

import pytest

from clef.review.cards import build_card
from clef.review.store import ReviewStore
from clef.safety.never import NeverAutomateError
from clef.safety.outbox import ReviewOutbox

from .helpers import MEMBER_USER_ID, OWNER_USER_ID, REVIEW_CHANNEL_ID, WATCHED_CHANNEL_ID
from .review_helpers import flag_for
from .test_review_discord import FakeReviewChannel


def _card(tmp_path: Path, set_id: str = "sh-01") -> Any:
    store = ReviewStore(tmp_path / "m.db")
    flag = store.get(store.add_flag(flag_for(set_id)))
    assert flag is not None
    return build_card(flag, OWNER_USER_ID)


def test_posts_a_card_in_the_review_channel(tmp_path: Path) -> None:
    async def scenario() -> None:
        channel = FakeReviewChannel()
        outbox = ReviewOutbox(cast(Any, channel), REVIEW_CHANNEL_ID, OWNER_USER_ID)
        card_id = await outbox.send_card(_card(tmp_path))
        assert card_id == 800000000000000001
        assert channel.sent[0].allowed_mentions.users == [
            __import__("discord").Object(OWNER_USER_ID)
        ]

    asyncio.run(scenario())


def test_refuses_any_other_channel(tmp_path: Path) -> None:
    async def scenario() -> None:
        channel = FakeReviewChannel(id=WATCHED_CHANNEL_ID)
        outbox = ReviewOutbox(cast(Any, channel), REVIEW_CHANNEL_ID, OWNER_USER_ID)
        with pytest.raises(NeverAutomateError, match="review channel"):
            await outbox.send_card(_card(tmp_path))
        assert channel.sent == []

    asyncio.run(scenario())


def test_refuses_a_channel_without_an_id(tmp_path: Path) -> None:
    class NoId:
        async def send(self, *a: Any, **k: Any) -> None:
            raise AssertionError("must not be called")

    async def scenario() -> None:
        outbox = ReviewOutbox(cast(Any, NoId()), REVIEW_CHANNEL_ID, OWNER_USER_ID)
        with pytest.raises(NeverAutomateError):
            await outbox.send_card(_card(tmp_path))

    asyncio.run(scenario())


def test_refuses_to_ping_anyone_but_the_owner(tmp_path: Path) -> None:
    async def scenario() -> None:
        channel = FakeReviewChannel()
        outbox = ReviewOutbox(cast(Any, channel), REVIEW_CHANNEL_ID, OWNER_USER_ID)
        card = replace(_card(tmp_path), ping_user_id=MEMBER_USER_ID)
        with pytest.raises(NeverAutomateError, match="owner"):
            await outbox.send_card(card)
        assert channel.sent == []

    asyncio.run(scenario())

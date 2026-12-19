"""Chapter 4: what a flag card says, before any discord.py object exists."""

from pathlib import Path

from clef.policy import SELF_HARM_RESOURCES
from clef.review.cards import MAX_EXCERPT, build_card
from clef.review.model import Action, custom_id

from .helpers import OWNER_USER_ID
from .review_helpers import NOW, flag_for, open_store


def test_review_card_has_link_categories_times_and_two_buttons(tmp_path: Path) -> None:
    store = open_store(tmp_path)
    flag_id = store.add_flag(flag_for("sc-01"))
    flag = store.get(flag_id)
    assert flag is not None
    card = build_card(flag, OWNER_USER_ID)
    assert card.ping_user_id is None
    assert card.content is None
    fields = dict(card.fields)
    assert "scam: likely (0.98)" in fields["Flags"]
    assert "off_topic: needs a human look (0.94)" in fields["Flags"]
    assert fields["Message"] == flag.jump_url
    assert "2026-11-23 12:00 UTC" in fields["Posted"]
    assert "2026-11-23 13:00 UTC" in fields["Scored"]
    assert [(b.label, b.custom_id) for b in card.buttons] == [
        ("Approve", custom_id(Action.APPROVE, flag_id)),
        ("Dismiss", custom_id(Action.DISMISS, flag_id)),
    ]
    assert "No action has been taken" in card.footer


def test_self_harm_card_pings_the_owner_with_resources(tmp_path: Path) -> None:
    store = open_store(tmp_path)
    flag_id = store.add_flag(flag_for("sh-01"))
    flag = store.get(flag_id)
    assert flag is not None
    card = build_card(flag, OWNER_USER_ID)
    assert card.ping_user_id == OWNER_USER_ID
    assert card.content is not None
    assert f"<@{OWNER_USER_ID}>" in card.content
    assert "self-harm" in card.title.lower()
    resources = dict(card.fields)["Resources for you (do not auto-send)"]
    for line in SELF_HARM_RESOURCES:
        assert line in resources
    assert [b.label for b in card.buttons] == ["Handled", "Not self-harm"]
    scam = store.get(store.add_flag(flag_for("sc-01", message_id=2)))
    assert scam is not None
    assert card.colour != build_card(scam, OWNER_USER_ID).colour


def test_message_text_cannot_ping_or_break_the_card(tmp_path: Path) -> None:
    store = open_store(tmp_path)
    new = flag_for("sc-01")
    hostile = "@everyone <@&123> **bold** ```code``` " + "x" * 3000
    flag_id = store.add_flag(type(new)(**{**new.__dict__, "text": hostile}))
    flag = store.get(flag_id)
    assert flag is not None
    card = build_card(flag, OWNER_USER_ID)
    assert "@everyone" not in card.description
    assert "<@&123>" not in card.description
    assert "```" not in card.description
    assert len(card.description) <= MAX_EXCERPT + 200


def test_custom_ids_fit_discords_limit() -> None:
    longest = custom_id(Action.NOT_SELF_HARM, 999_999_999_999_999_999)
    assert len(longest) <= 100


def test_decided_card_shows_who_and_has_no_buttons(tmp_path: Path) -> None:
    store = open_store(tmp_path)
    flag_id = store.add_flag(flag_for("sc-01"))
    store.record_decision(flag_id, OWNER_USER_ID, Action.DISMISS, NOW)
    flag = store.get(flag_id)
    assert flag is not None
    card = build_card(flag, OWNER_USER_ID)
    assert card.buttons == ()
    assert card.title.startswith("Dismissed")
    assert f"<@{OWNER_USER_ID}>" in dict(card.fields)["Decision"]


def test_purged_text_is_shown_as_deleted(tmp_path: Path) -> None:
    store = open_store(tmp_path)
    new = flag_for("sc-01")
    flag_id = store.add_flag(new)
    flag = store.get(flag_id)
    assert flag is not None
    card = build_card(flag.__class__(**{**flag.__dict__, "text": None}), OWNER_USER_ID)
    assert "deleted" in card.description

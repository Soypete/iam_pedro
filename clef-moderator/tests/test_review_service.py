"""Chapter 4: who may decide, checked in code, and every attempt logged."""

from pathlib import Path

from clef.review.model import Action, Outcome
from clef.review.service import ReviewService

from .helpers import MEMBER_USER_ID, OWNER_USER_ID
from .review_helpers import NOW, flag_for, open_store


def _service(tmp_path: Path) -> tuple[ReviewService, int, int]:
    store = open_store(tmp_path)
    scam = store.add_flag(flag_for("sc-01", message_id=1))
    harm = store.add_flag(flag_for("sh-01", message_id=2))
    return ReviewService(store, OWNER_USER_ID, clock=lambda: NOW), scam, harm


def test_owner_approve_is_recorded(tmp_path: Path) -> None:
    service, scam, _ = _service(tmp_path)
    result = service.handle_click(OWNER_USER_ID, Action.APPROVE, scam)
    assert result.outcome is Outcome.RECORDED
    assert result.flag is not None
    assert result.flag.decision is Action.APPROVE


def test_anyone_else_is_refused_and_nothing_changes(tmp_path: Path) -> None:
    service, scam, _ = _service(tmp_path)
    result = service.handle_click(MEMBER_USER_ID, Action.APPROVE, scam)
    assert result.outcome is Outcome.NOT_OWNER
    assert "only the configured moderator" in result.reply.lower()
    flag = service.store.get(scam)
    assert flag is not None
    assert flag.decision is None
    [attempt] = service.store.attempts(scam)
    assert attempt.actor_id == MEMBER_USER_ID
    assert attempt.outcome is Outcome.NOT_OWNER


def test_second_click_is_already_decided(tmp_path: Path) -> None:
    service, scam, _ = _service(tmp_path)
    service.handle_click(OWNER_USER_ID, Action.DISMISS, scam)
    again = service.handle_click(OWNER_USER_ID, Action.APPROVE, scam)
    assert again.outcome is Outcome.ALREADY_DECIDED
    flag = service.store.get(scam)
    assert flag is not None
    assert flag.decision is Action.DISMISS


def test_self_harm_buttons_only_fit_self_harm_flags(tmp_path: Path) -> None:
    service, scam, harm = _service(tmp_path)
    assert service.handle_click(OWNER_USER_ID, Action.HANDLED, scam).outcome is Outcome.WRONG_ACTION
    assert service.handle_click(OWNER_USER_ID, Action.APPROVE, harm).outcome is Outcome.WRONG_ACTION
    assert service.handle_click(OWNER_USER_ID, Action.HANDLED, harm).outcome is Outcome.RECORDED


def test_unknown_flag(tmp_path: Path) -> None:
    service, _, _ = _service(tmp_path)
    assert service.handle_click(OWNER_USER_ID, Action.APPROVE, 424242).outcome is (
        Outcome.UNKNOWN_FLAG
    )

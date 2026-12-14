"""Chapter 8: tell people first. The bot reads a channel only after its disclosure date."""

import json
from datetime import date, timedelta
from pathlib import Path
from typing import Any

import pytest

from clef.bot.config import ConfigError, load_config
from clef.bot.intake import Intake, MemoryQueue, Skip
from clef.care.disclosure import main, render_disclosure

from .fake_discord import POSTED_AT, FakeChannel, FakeMessage
from .helpers import BOT_EXAMPLE_CONFIG, FAKE_TOKEN, WATCHED_CHANNEL_ID, load_json


def _config(tmp_path: Path, **changes: Any) -> Path:
    doc = load_json(BOT_EXAMPLE_CONFIG) | changes
    path = tmp_path / "bot.json"
    path.write_text(json.dumps(doc), encoding="utf-8")
    return path


def test_the_template_says_what_people_need_to_know() -> None:
    text = render_disclosure(load_config(BOT_EXAMPLE_CONFIG))
    for must in (
        f"<#{WATCHED_CHANNEL_ID}>",
        "A bot reviews messages",
        "A person makes every decision",
        "never deletes, times out, kicks or bans",
        "30 days",
        "only ids and scores",
        "not sent to any outside service",
    ):
        assert must in text, must
    assert "{" not in text  # every placeholder filled


def test_retention_days_come_from_the_config(tmp_path: Path) -> None:
    text = render_disclosure(load_config(_config(tmp_path, retention_days=14)))
    assert "14 days" in text


def test_disclosure_dates_are_checked(tmp_path: Path) -> None:
    with pytest.raises(ConfigError, match="disclosures"):
        load_config(_config(tmp_path, disclosures={"222222222222222222": "next tuesday"}))
    with pytest.raises(ConfigError, match="not a watched channel"):
        load_config(_config(tmp_path, disclosures={"999999999999999999": "2026-11-20"}))


def _intake(tmp_path: Path, disclosures: dict[str, str]) -> Intake:
    config = load_config(_config(tmp_path, disclosures=disclosures))
    return Intake(config, MemoryQueue(10))


def test_a_channel_without_a_disclosure_is_not_read(tmp_path: Path) -> None:
    from clef.bot.gateway import to_incoming

    intake = _intake(tmp_path, {})
    message = to_incoming(FakeMessage("anyone know why my goroutine leaks?"))
    assert intake.handle(message) is Skip.NOT_DISCLOSED


def test_a_message_from_before_the_disclosure_date_is_not_read(tmp_path: Path) -> None:
    from clef.bot.gateway import to_incoming

    later = (POSTED_AT.date() + timedelta(days=1)).isoformat()
    intake = _intake(tmp_path, {"222222222222222222": later})
    assert intake.handle(to_incoming(FakeMessage("a message posted before the notice"))) is (
        Skip.NOT_DISCLOSED
    )
    same_day = POSTED_AT.date().isoformat()
    intake = _intake(tmp_path, {"222222222222222222": same_day})
    assert intake.handle(to_incoming(FakeMessage("a message posted after the notice"))) is None


def test_the_example_config_has_a_disclosure_for_its_test_channel() -> None:
    config = load_config(BOT_EXAMPLE_CONFIG)
    assert config.disclosures == {WATCHED_CHANNEL_ID: date(2026, 11, 20)}
    assert FakeChannel().id == WATCHED_CHANNEL_ID


def test_clef_disclosure_prints_the_text(capsys: pytest.CaptureFixture[str]) -> None:
    assert main(["--config", str(BOT_EXAMPLE_CONFIG)]) == 0
    assert "A bot reviews messages" in capsys.readouterr().out


def test_check_lists_disclosure_per_channel(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch, capsys: pytest.CaptureFixture[str]
) -> None:
    from clef.bot.__main__ import main as bot_main
    from clef.bot.config import TOKEN_ENV_VAR

    monkeypatch.setenv(TOKEN_ENV_VAR, FAKE_TOKEN)
    assert bot_main(["--config", str(BOT_EXAMPLE_CONFIG), "--check"]) == 0
    assert "disclosed 2026-11-20" in capsys.readouterr().out
    assert bot_main(["--config", str(_config(tmp_path, disclosures={})), "--check"]) == 0
    assert "NOT disclosed: the bot will not read it" in capsys.readouterr().out

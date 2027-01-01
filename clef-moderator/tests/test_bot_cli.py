"""Chapter 3: ``clef-bot`` checks its setup offline and never prints the token."""

import json
from pathlib import Path

import pytest

from clef.bot.__main__ import main
from clef.bot.config import TOKEN_ENV_VAR

from .helpers import BOT_EXAMPLE_CONFIG, FAKE_TOKEN, load_json


def test_check_prints_a_summary_without_the_token(
    monkeypatch: pytest.MonkeyPatch, capsys: pytest.CaptureFixture[str]
) -> None:
    monkeypatch.setenv(TOKEN_ENV_VAR, FAKE_TOKEN)
    assert main(["--config", str(BOT_EXAMPLE_CONFIG), "--check"]) == 0
    out, err = capsys.readouterr()
    assert FAKE_TOKEN not in out + err
    assert "token: set (redacted)" in out
    assert "222222222222222222" in out
    assert "review channel: 333333333333333333" in out
    assert "owner (only moderator): 444444444444444444" in out
    assert "database: moderator.db" in out


def test_missing_token_exits_2_and_says_which_variable(
    monkeypatch: pytest.MonkeyPatch, capsys: pytest.CaptureFixture[str]
) -> None:
    monkeypatch.delenv(TOKEN_ENV_VAR, raising=False)
    assert main(["--config", str(BOT_EXAMPLE_CONFIG), "--check"]) == 2
    assert TOKEN_ENV_VAR in capsys.readouterr().err


def test_a_config_file_holding_the_token_value_is_refused(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch, capsys: pytest.CaptureFixture[str]
) -> None:
    doc = load_json(BOT_EXAMPLE_CONFIG)
    doc["_note"] = f"oops pasted {FAKE_TOKEN}"
    path = tmp_path / "bot.json"
    path.write_text(json.dumps(doc), encoding="utf-8")
    monkeypatch.setenv(TOKEN_ENV_VAR, FAKE_TOKEN)
    assert main(["--config", str(path), "--check"]) == 2
    out, err = capsys.readouterr()
    assert FAKE_TOKEN not in out + err
    assert "holds the bot token" in err


def test_invite_url_is_built_offline_with_the_narrow_permissions(
    capsys: pytest.CaptureFixture[str],
) -> None:
    assert main(["--invite-url", "123456789012345678"]) == 0
    url = capsys.readouterr().out.strip()
    assert url.startswith("https://discord.com/oauth2/authorize?client_id=123456789012345678")
    assert "scope=bot" in url
    # view, send, embed links, read history, and (deployment) moderate members for timeouts
    assert "permissions=1099511712768" in url


def test_there_is_no_token_flag() -> None:
    with pytest.raises(SystemExit):
        main(["--token", FAKE_TOKEN])


def test_demo_flags_come_from_recorded_results_and_are_idempotent(tmp_path: Path) -> None:
    from clef.bot.__main__ import add_demo_flags
    from clef.bot.config import load_config
    from clef.policy import Route
    from clef.review.store import ReviewStore

    config = load_config(BOT_EXAMPLE_CONFIG)
    store = ReviewStore(tmp_path / "m.db")
    first = add_demo_flags(store, config, ["sc-01", "sh-01"])
    assert add_demo_flags(store, config, ["sc-01", "sh-01"]) == first
    routes = [store.get(i).route for i in first]  # type: ignore[union-attr]
    assert routes == [Route.REVIEW, Route.OWNER_PING]


def test_a_benign_demo_id_is_refused(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch, capsys: pytest.CaptureFixture[str]
) -> None:
    doc = load_json(BOT_EXAMPLE_CONFIG)
    doc["database"] = str(tmp_path / "m.db")
    path = tmp_path / "bot.json"
    path.write_text(json.dumps(doc), encoding="utf-8")
    monkeypatch.setenv(TOKEN_ENV_VAR, FAKE_TOKEN)
    assert main(["--config", str(path), "--demo-card", "bt-01"]) == 2
    assert "log_only" in capsys.readouterr().err
    assert not (tmp_path / "m.db").exists()  # refused before the database is opened

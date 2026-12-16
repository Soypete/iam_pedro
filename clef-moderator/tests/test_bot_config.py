"""Chapter 3: bot config. The token comes only from the environment."""

import json
import logging
from pathlib import Path
from typing import Any

import pytest

from clef.bot.config import (
    TOKEN_ENV_VAR,
    BotToken,
    ConfigError,
    RedactSecret,
    load_config,
    load_token,
)

from .helpers import (
    BOT_EXAMPLE_CONFIG,
    FAKE_TOKEN,
    GUILD_ID,
    OWNER_USER_ID,
    REVIEW_CHANNEL_ID,
    WATCHED_CHANNEL_ID,
    load_json,
)


def _write(tmp_path: Path, doc: dict[str, Any]) -> Path:
    path = tmp_path / "bot.json"
    path.write_text(json.dumps(doc), encoding="utf-8")
    return path


def _example() -> dict[str, Any]:
    doc = load_json(BOT_EXAMPLE_CONFIG)
    assert isinstance(doc, dict)
    return doc


# --- the token -------------------------------------------------------------------


def test_token_comes_from_the_environment() -> None:
    token = load_token({TOKEN_ENV_VAR: f"  {FAKE_TOKEN}\n"})
    assert token.reveal() == FAKE_TOKEN


def test_missing_token_is_refused_without_echoing_anything() -> None:
    with pytest.raises(ConfigError, match=TOKEN_ENV_VAR):
        load_token({})
    with pytest.raises(ConfigError, match=TOKEN_ENV_VAR):
        load_token({TOKEN_ENV_VAR: "   "})


def test_token_with_inner_whitespace_is_refused_and_not_echoed() -> None:
    with pytest.raises(ConfigError) as err:
        load_token({TOKEN_ENV_VAR: "abc def"})
    assert "abc" not in str(err.value)


def test_token_never_shows_in_repr_str_or_format() -> None:
    token = BotToken(FAKE_TOKEN)
    for shown in (repr(token), str(token), f"{token}", f"{token!r}"):
        assert FAKE_TOKEN not in shown
        assert "redacted" in shown


def test_redact_filter_scrubs_the_token_from_log_records(
    caplog: pytest.LogCaptureFixture,
) -> None:
    logger = logging.getLogger("test.redact")
    redact = RedactSecret(BotToken(FAKE_TOKEN))
    logger.addFilter(redact)
    try:
        with caplog.at_level(logging.INFO, logger="test.redact"):
            logger.info("header Authorization: Bot %s", FAKE_TOKEN)
            logger.info(f"inline {FAKE_TOKEN}")
    finally:
        logger.removeFilter(redact)
    assert FAKE_TOKEN not in caplog.text
    assert caplog.text.count("<redacted>") == 2


# --- the config file -------------------------------------------------------------


def test_example_config_loads() -> None:
    config = load_config(BOT_EXAMPLE_CONFIG)
    assert config.guild_id == GUILD_ID
    assert config.review_channel_id == REVIEW_CHANNEL_ID
    assert config.watch_channels == {
        WATCHED_CHANNEL_ID: (
            "local LLMs: running models with llama.cpp, model downloads, GPU setup and prompts"
        )
    }
    assert config.min_length == 8
    assert config.max_queue == 1000
    assert config.owner_user_id == OWNER_USER_ID
    assert config.database == Path("moderator.db")


def test_example_config_holds_no_token_shaped_value() -> None:
    text = BOT_EXAMPLE_CONFIG.read_text(encoding="utf-8")
    assert "token" not in json.dumps(_example() | {"_note": ""}).lower()
    assert "DISCORD_BOT_TOKEN" in text  # only inside the note telling you where it goes


@pytest.mark.parametrize("key", ["token", "bot_token", "DISCORD_BOT_TOKEN", "secret"])
def test_config_with_a_token_field_is_refused(tmp_path: Path, key: str) -> None:
    doc = _example() | {key: "anything"}
    with pytest.raises(ConfigError, match=TOKEN_ENV_VAR):
        load_config(_write(tmp_path, doc))


def test_nested_token_field_is_refused(tmp_path: Path) -> None:
    doc = _example()
    doc["watch_channels"] = {"222222222222222222": "topic", "token": "x"}
    with pytest.raises(ConfigError, match=TOKEN_ENV_VAR):
        load_config(_write(tmp_path, doc))


def test_unknown_field_is_refused(tmp_path: Path) -> None:
    with pytest.raises(ConfigError, match="unknown"):
        load_config(_write(tmp_path, _example() | {"surprise": 1}))


@pytest.mark.parametrize(
    "missing", ["guild_id", "watch_channels", "review_channel_id", "owner_user_id"]
)
def test_missing_field_is_refused(tmp_path: Path, missing: str) -> None:
    doc = _example()
    del doc[missing]
    with pytest.raises(ConfigError, match=missing):
        load_config(_write(tmp_path, doc))


@pytest.mark.parametrize("bad", ["12", "abc", 111111111111111111, "", "-111111111111111111"])
def test_ids_must_be_snowflake_strings(tmp_path: Path, bad: object) -> None:
    with pytest.raises(ConfigError, match="guild_id"):
        load_config(_write(tmp_path, _example() | {"guild_id": bad}))


def test_review_channel_must_not_be_watched(tmp_path: Path) -> None:
    doc = _example()
    doc["watch_channels"] = {"333333333333333333": "the review channel itself"}
    with pytest.raises(ConfigError, match="review"):
        load_config(_write(tmp_path, doc))


def test_needs_at_least_one_watched_channel_with_a_topic(tmp_path: Path) -> None:
    with pytest.raises(ConfigError, match="watch_channels"):
        load_config(_write(tmp_path, _example() | {"watch_channels": {}}))
    with pytest.raises(ConfigError, match="topic"):
        load_config(_write(tmp_path, _example() | {"watch_channels": {"222222222222222222": ""}}))


@pytest.mark.parametrize(
    ("field", "bad"), [("min_length", 0), ("max_queue", 0), ("min_length", True)]
)
def test_limits_must_be_positive_integers(tmp_path: Path, field: str, bad: object) -> None:
    with pytest.raises(ConfigError, match=field):
        load_config(_write(tmp_path, _example() | {field: bad}))


def test_wrong_version_is_refused(tmp_path: Path) -> None:
    with pytest.raises(ConfigError, match="version"):
        load_config(_write(tmp_path, _example() | {"version": 99}))


def test_owner_must_be_a_snowflake(tmp_path: Path) -> None:
    with pytest.raises(ConfigError, match="owner_user_id"):
        load_config(_write(tmp_path, _example() | {"owner_user_id": "me"}))


def test_database_must_be_a_db_file_path(tmp_path: Path) -> None:
    with pytest.raises(ConfigError, match="database"):
        load_config(_write(tmp_path, _example() | {"database": ""}))
    with pytest.raises(ConfigError, match="database"):
        load_config(_write(tmp_path, _example() | {"database": "notes.txt"}))


def test_scoring_and_retention_settings() -> None:
    config = load_config(BOT_EXAMPLE_CONFIG)
    assert config.retention_days == 30
    assert config.scoring.interval_s == 600
    assert config.scoring.max_jobs_per_window == 200


@pytest.mark.parametrize(
    "scoring",
    [{"interval_s": 5, "max_jobs_per_window": 10}, {"interval_s": 600}, {"extra": 1}],
)
def test_bad_scoring_settings_are_refused(tmp_path: Path, scoring: object) -> None:
    with pytest.raises(ConfigError, match="scoring"):
        load_config(_write(tmp_path, _example() | {"scoring": scoring}))


def test_retention_must_be_at_least_one_day(tmp_path: Path) -> None:
    with pytest.raises(ConfigError, match="retention_days"):
        load_config(_write(tmp_path, _example() | {"retention_days": 0}))


def test_test_bot_authors_parses_snowflakes(tmp_path: Path) -> None:
    doc = _example() | {"test_bot_authors": ["700000000000000001"]}
    assert load_config(_write(tmp_path, doc)).test_bot_authors == frozenset({700000000000000001})


@pytest.mark.parametrize("bad", ["700000000000000001", ["not-an-id"], {"a": 1}])
def test_test_bot_authors_rejects_anything_but_a_list_of_ids(tmp_path: Path, bad: object) -> None:
    with pytest.raises(ConfigError, match="test_bot_authors"):
        load_config(_write(tmp_path, _example() | {"test_bot_authors": bad}))

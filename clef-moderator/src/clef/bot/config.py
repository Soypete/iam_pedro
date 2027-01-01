"""Bot settings: ids from a small JSON file, the token only from the environment.

The token is wrapped in ``BotToken`` so that printing, logging or formatting it
shows ``<redacted>``. Only ``reveal()`` returns the value, and only the line that
connects to Discord calls it.
"""

from __future__ import annotations

import json
import logging
import re
from collections.abc import Mapping
from dataclasses import dataclass, field
from datetime import date
from pathlib import Path

TOKEN_ENV_VAR = "DISCORD_BOT_TOKEN"  # noqa: S105 - the variable name, not a token
CONFIG_VERSION = 1
_SNOWFLAKE = re.compile(r"[1-9][0-9]{16,19}")
_FORBIDDEN_KEY_PARTS = ("token", "secret", "password")


class ConfigError(ValueError):
    """A setting we refuse to start with. Messages never include the token."""


class BotToken:
    """The bot token. Its repr and str never show the value."""

    __slots__ = ("_value",)

    def __init__(self, value: str) -> None:
        self._value = value

    def reveal(self) -> str:
        return self._value

    def __repr__(self) -> str:
        return "BotToken(<redacted>)"

    __str__ = __repr__

    def __format__(self, spec: str) -> str:
        return repr(self)


def load_token(environ: Mapping[str, str]) -> BotToken:
    value = environ.get(TOKEN_ENV_VAR, "").strip()
    if not value:
        raise ConfigError(
            f"set {TOKEN_ENV_VAR} in your shell (the token is never read from a file)"
        )
    if any(ch.isspace() for ch in value):
        raise ConfigError(f"{TOKEN_ENV_VAR} holds whitespace; paste the token alone")
    return BotToken(value)


class RedactSecret(logging.Filter):
    """Replace the token with ``<redacted>`` in any log record that passes through."""

    def __init__(self, token: BotToken) -> None:
        super().__init__()
        self._value = token.reveal()

    def filter(self, record: logging.LogRecord) -> bool:
        message = record.getMessage()
        if self._value in message:
            record.msg = message.replace(self._value, "<redacted>")
            record.args = None
        return True


@dataclass(frozen=True)
class ScoringConfig:
    interval_s: int = 600
    """How often the bot checks for a scoring window (60 or more)."""
    max_jobs_per_window: int = 200


@dataclass(frozen=True)
class SafetyConfig:
    remind_after_s: int = 3600
    """Re-ping the owner about an open self-harm card after this long (60 or more)."""
    max_reminders: int = 2


@dataclass(frozen=True)
class ActionsConfig:
    enabled: bool = False
    """Off by default: with it off the bot only posts cards, as in the tutorial."""
    policy: Path = Path("policy/actions.v1.json")
    rules_url: str = ""
    """Linked from every warning. Required when actions are enabled."""


@dataclass(frozen=True)
class BotConfig:
    guild_id: int
    watch_channels: Mapping[int, str]
    """Channel id -> channel topic (sent to Clef with each message)."""
    review_channel_id: int
    owner_user_id: int
    """The only moderator. Only this user's clicks are recorded; self-harm flags ping them."""
    database: Path = Path("moderator.db")
    min_length: int = 8
    """Skip messages shorter than this, after folding whitespace."""
    max_queue: int = 1000
    retention_days: int = 30
    """Flagged text is kept until the decision plus this many days."""
    scoring: ScoringConfig = ScoringConfig()
    safety: SafetyConfig = SafetyConfig()
    disclosures: Mapping[int, date] = field(default_factory=dict)
    """Watched channel id -> the date the server rules started telling people about the bot."""
    actions: ActionsConfig = ActionsConfig()
    health_port: int = 0
    """Serve /healthz and /metrics on this port; 0 turns the endpoint off."""
    test_bot_authors: frozenset[int] = frozenset()
    """TEST SERVER ONLY: bot user ids whose messages are scored like a member's, so a
    tester bot can post the synthetic set (the live suite). Empty everywhere else."""


_REQUIRED = {"version", "guild_id", "watch_channels", "review_channel_id", "owner_user_id"}
_OPTIONAL = {
    "_note",
    "min_length",
    "max_queue",
    "database",
    "retention_days",
    "scoring",
    "safety",
    "disclosures",
    "actions",
    "health_port",
    "test_bot_authors",
}


def _refuse_secret_keys(value: object, where: str) -> None:
    if isinstance(value, dict):
        for key, inner in value.items():
            if any(part in str(key).lower() for part in _FORBIDDEN_KEY_PARTS):
                raise ConfigError(
                    f"{where}: field {key!r} is not allowed; the bot token comes only from "
                    f"{TOKEN_ENV_VAR}"
                )
            _refuse_secret_keys(inner, where)


def snowflake(value: object, where: str) -> int:
    """Discord ids are written as strings of digits, so JSON tools can't round them."""
    if not isinstance(value, str) or not _SNOWFLAKE.fullmatch(value):
        raise ConfigError(f"{where}: expected a Discord id as a string of 17-20 digits")
    return int(value)


def positive_int(value: object, where: str) -> int:
    if isinstance(value, bool) or not isinstance(value, int) or value < 1:
        raise ConfigError(f"{where}: expected a whole number, 1 or more")
    return value


def read_config_doc(path: Path, required: set[str], optional: set[str]) -> dict[str, object]:
    """Read a config file and check its top-level fields. Used by later chapters too."""
    try:
        doc = json.loads(path.read_text(encoding="utf-8"))
    except ValueError:
        raise ConfigError(f"{path.name}: not JSON") from None
    if not isinstance(doc, dict):
        raise ConfigError(f"{path.name}: expected an object")
    _refuse_secret_keys(doc, path.name)
    version = doc.get("version")
    if isinstance(version, bool) or version != CONFIG_VERSION:
        raise ConfigError(f"{path.name}: expected config version {CONFIG_VERSION}")
    extra = set(doc) - required - optional
    if extra:
        raise ConfigError(f"{path.name}: unknown field(s) {sorted(extra)}")
    missing = required - set(doc)
    if missing:
        raise ConfigError(f"{path.name}: missing {sorted(missing)}")
    return doc


def parse_watch_channels(raw: object) -> dict[int, str]:
    if not isinstance(raw, dict) or not raw:
        raise ConfigError("watch_channels: list at least one channel id -> topic")
    channels: dict[int, str] = {}
    for key, topic in raw.items():
        channel_id = snowflake(key, "watch_channels")
        if not isinstance(topic, str) or not topic.strip():
            raise ConfigError(f"watch_channels.{key}: needs a non-empty channel topic")
        channels[channel_id] = topic.strip()
    return channels


def database_path(value: object) -> Path:
    if not isinstance(value, str) or not value.strip() or not value.endswith(".db"):
        raise ConfigError("database: expected a file path ending in .db")
    return Path(value)


def parse_scoring(raw: object) -> ScoringConfig:
    fields = {"interval_s", "max_jobs_per_window"}
    if not isinstance(raw, dict) or set(raw) != fields:
        raise ConfigError(f"scoring: expected exactly {sorted(fields)}")
    interval = positive_int(raw["interval_s"], "scoring.interval_s")
    if interval < 60:
        raise ConfigError("scoring.interval_s: 60 seconds or more")
    return ScoringConfig(interval, positive_int(raw["max_jobs_per_window"], "scoring.max_jobs"))


def parse_safety(raw: object) -> SafetyConfig:
    fields = {"remind_after_s", "max_reminders"}
    if not isinstance(raw, dict) or set(raw) != fields:
        raise ConfigError(f"safety: expected exactly {sorted(fields)}")
    after = positive_int(raw["remind_after_s"], "safety.remind_after_s")
    if after < 60:
        raise ConfigError("safety.remind_after_s: 60 seconds or more")
    count = raw["max_reminders"]
    if isinstance(count, bool) or not isinstance(count, int) or not 0 <= count <= 5:
        raise ConfigError("safety.max_reminders: a whole number from 0 to 5")
    return SafetyConfig(after, count)


def parse_disclosures(raw: object, watched: Mapping[int, str]) -> dict[int, date]:
    if not isinstance(raw, dict):
        raise ConfigError("disclosures: expected channel id -> YYYY-MM-DD")
    out: dict[int, date] = {}
    for key, value in raw.items():
        channel_id = snowflake(key, "disclosures")
        if channel_id not in watched:
            raise ConfigError(f"disclosures: {key} is not a watched channel")
        bad = ConfigError(f"disclosures.{key}: expected a date like 2026-11-24")
        if not isinstance(value, str):
            raise bad
        try:
            out[channel_id] = date.fromisoformat(value)
        except ValueError:
            raise bad from None
    return out


def parse_actions(raw: object) -> ActionsConfig:
    fields = {"enabled", "policy", "rules_url"}
    if not isinstance(raw, dict) or not set(raw) <= fields or "enabled" not in raw:
        raise ConfigError(f"actions: expected {sorted(fields)} (enabled required)")
    enabled = raw["enabled"]
    if not isinstance(enabled, bool):
        raise ConfigError("actions.enabled: expected true or false")
    policy = raw.get("policy", "policy/actions.v1.json")
    if not isinstance(policy, str) or not policy.endswith(".json"):
        raise ConfigError("actions.policy: expected a path to a .json file")
    rules_url = raw.get("rules_url", "")
    if not isinstance(rules_url, str) or (rules_url and not rules_url.startswith("https://")):
        raise ConfigError("actions.rules_url: expected an https:// link to the server rules")
    if enabled and not rules_url:
        raise ConfigError("actions.rules_url: required when actions are enabled")
    return ActionsConfig(enabled, Path(policy), rules_url)


def parse_port(value: object) -> int:
    if isinstance(value, bool) or not isinstance(value, int) or not 0 <= value <= 65535:
        raise ConfigError("health_port: expected 0 (off) or a port number")
    return value


def parse_test_bot_authors(raw: object) -> frozenset[int]:
    if not isinstance(raw, list):
        raise ConfigError("test_bot_authors: expected a list of bot user ids")
    return frozenset(snowflake(v, "test_bot_authors") for v in raw)


def load_config(path: Path) -> BotConfig:
    doc = read_config_doc(path, _REQUIRED, _OPTIONAL)
    channels = parse_watch_channels(doc["watch_channels"])
    review = snowflake(doc["review_channel_id"], "review_channel_id")
    if review in channels:
        raise ConfigError("review_channel_id must not be a watched channel")
    return BotConfig(
        guild_id=snowflake(doc["guild_id"], "guild_id"),
        watch_channels=channels,
        review_channel_id=review,
        owner_user_id=snowflake(doc["owner_user_id"], "owner_user_id"),
        database=database_path(doc.get("database", "moderator.db")),
        min_length=positive_int(doc.get("min_length", 8), "min_length"),
        max_queue=positive_int(doc.get("max_queue", 1000), "max_queue"),
        retention_days=positive_int(doc.get("retention_days", 30), "retention_days"),
        scoring=parse_scoring(doc["scoring"]) if "scoring" in doc else ScoringConfig(),
        safety=parse_safety(doc["safety"]) if "safety" in doc else SafetyConfig(),
        disclosures=parse_disclosures(doc.get("disclosures", {}), channels),
        actions=parse_actions(doc["actions"]) if "actions" in doc else ActionsConfig(),
        health_port=parse_port(doc.get("health_port", 0)),
        test_bot_authors=parse_test_bot_authors(doc.get("test_bot_authors", [])),
    )

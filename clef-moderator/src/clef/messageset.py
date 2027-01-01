"""The synthetic labelled message set (JSON Lines)."""

from __future__ import annotations

import json
from dataclasses import dataclass
from pathlib import Path

from .policy import CATEGORIES


class MessageSetError(ValueError):
    """A line in the message set that we refuse."""


@dataclass(frozen=True)
class LabelledMessage:
    id: str
    channel_topic: str
    text: str
    labels: tuple[str, ...]
    """Categories a moderator should see this message under. Empty means benign."""
    slice: str
    note: str = ""


_REQUIRED = {"id", "channel_topic", "text", "labels", "slice"}
_FIELDS = _REQUIRED | {"note"}


def _parse_line(number: int, raw: object) -> LabelledMessage:
    where = f"line {number}"
    if not isinstance(raw, dict):
        raise MessageSetError(f"{where}: expected an object")
    extra = set(raw) - _FIELDS
    if extra:
        raise MessageSetError(f"{where}: unknown field(s) {sorted(extra)}")
    missing = _REQUIRED - set(raw)
    if missing:
        raise MessageSetError(f"{where}: missing {sorted(missing)}")
    for key in ("id", "channel_topic", "text", "slice"):
        if not isinstance(raw[key], str) or not raw[key].strip():
            raise MessageSetError(f"{where}: {key} must be non-empty text")
    labels = raw["labels"]
    if not isinstance(labels, list) or not all(isinstance(lab, str) for lab in labels):
        raise MessageSetError(f"{where}: labels must be a list of strings")
    unknown = set(labels) - set(CATEGORIES)
    if unknown:
        raise MessageSetError(f"{where}: unknown label(s) {sorted(unknown)}")
    note = raw.get("note", "")
    if not isinstance(note, str):
        raise MessageSetError(f"{where}: note must be text")
    return LabelledMessage(
        id=raw["id"],
        channel_topic=raw["channel_topic"],
        text=raw["text"],
        labels=tuple(labels),
        slice=raw["slice"],
        note=note,
    )


def load_message_set(path: Path) -> list[LabelledMessage]:
    messages: list[LabelledMessage] = []
    seen: set[str] = set()
    for number, line in enumerate(path.read_text(encoding="utf-8").splitlines(), start=1):
        if not line.strip():
            continue
        try:
            raw = json.loads(line)
        except ValueError:
            raise MessageSetError(f"line {number}: not JSON") from None
        message = _parse_line(number, raw)
        if message.id in seen:
            raise MessageSetError(f"line {number}: duplicate id {message.id!r}")
        seen.add(message.id)
        messages.append(message)
    if not messages:
        raise MessageSetError(f"{path.name}: no messages")
    return messages

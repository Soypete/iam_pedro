"""Turn a message and its channel topic into Clef's ``state`` text."""

from __future__ import annotations

from .client import QuestionError


def _one_line(value: str) -> str:
    return " ".join(value.split())


def format_state(text: str, channel_topic: str) -> str:
    """Two lines: the channel topic, then the message.

    Newlines inside either part are folded to spaces, so a message can't add a
    second ``Channel topic:`` line and change what "on topic" means.
    """
    topic, message = _one_line(channel_topic), _one_line(text)
    if not topic:
        raise QuestionError("channel topic must be non-empty")
    if not message:
        raise QuestionError("state must be non-empty text")
    return f"Channel topic: {topic}\nMessage: {message}"

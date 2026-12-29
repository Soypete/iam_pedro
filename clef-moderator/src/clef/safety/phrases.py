"""A phrase matcher for safety lists that need no model score.

Two lists use it: self-harm phrases (checked in the gateway, flagged at once
before Clef scores) and threat phrases (checked in the scorer, only when Clef did
not flag the message). Matching folds case, spacing, apostrophes and hyphens and
needs whole words. The lists err toward flagging, on purpose: a false alarm costs
one click.
"""

from __future__ import annotations

import json
import re
from collections.abc import Sequence
from pathlib import Path

RIGHT_QUOTE = "\N{RIGHT SINGLE QUOTATION MARK}"
LEFT_QUOTE = "\N{LEFT SINGLE QUOTATION MARK}"


class PhraseError(ValueError):
    """A phrase list we refuse."""


def normalise(text: str) -> str:
    text = text.lower().replace(RIGHT_QUOTE, "").replace(LEFT_QUOTE, "").replace("'", "")
    text = text.replace("-", " ")
    return " ".join(text.split())


class PhraseMatcher:
    def __init__(self, phrases: Sequence[str]) -> None:
        cleaned = [normalise(p) for p in phrases]
        if not cleaned or any(not p for p in cleaned):
            raise PhraseError("the phrase list must hold non-empty phrases")
        self.phrases = tuple(dict.fromkeys(cleaned))
        alternatives = "|".join(re.escape(p) for p in sorted(self.phrases, key=len, reverse=True))
        self._pattern = re.compile(rf"\b(?:{alternatives})\b")

    def match(self, text: str) -> str | None:
        """The first phrase found, or None."""
        found = self._pattern.search(normalise(text))
        return found.group(0) if found else None


def load_phrases(path: Path) -> PhraseMatcher:
    doc = json.loads(path.read_text(encoding="utf-8"))
    if not isinstance(doc, dict) or doc.get("version") != 1:
        raise PhraseError(f"{path.name}: expected phrase list version 1")
    phrases = doc.get("phrases")
    if not isinstance(phrases, list) or not all(isinstance(p, str) for p in phrases):
        raise PhraseError(f"{path.name}: phrases must be a list of text")
    return PhraseMatcher(phrases)

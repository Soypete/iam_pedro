"""Is this a scoring window? Read ``GET /v1/models`` and decide, without changing anything.

pedrogpt holds one model at a time. Sending a Clef request while another model is
loaded makes the router swap it out, which would stall whoever is using it. So:

- Clef already loaded: score.
- Nothing loaded: score (loading Clef displaces nobody).
- Another model loaded: wait, unless the owner has declared a window
  (``clef-score-queue --window``), meaning they know it is idle.
- Anything loading, or a status we don't recognise: wait.

The scorer never unloads a model; it only ever sends GET /v1/models and
POST /v1/systemone. The /v1/models shape (``data[].status.value`` with "loaded",
"unloaded" or "loading") was checked against the real server on 2026-11-23; see
fixtures/models/router.json.
"""

from __future__ import annotations

from collections.abc import Callable
from dataclasses import dataclass
from typing import Protocol

CLEF = "clef"
_LOADED = {"loaded"}
_LOADING = {"loading"}
_IDLE = {"unloaded"}


class ModelsError(ValueError):
    """A /v1/models body we can't read. The scorer waits."""


@dataclass(frozen=True)
class ModelStatus:
    loaded: frozenset[str]
    loading: frozenset[str]
    unknown: frozenset[str]


def _status_value(entry: dict[str, object]) -> str:
    if "status" not in entry:
        return "loaded"  # a single-model llama-server lists only the model it serves
    status = entry["status"]
    if isinstance(status, dict):
        status = status.get("value")
    if not isinstance(status, str):
        raise ModelsError("model status must be text or {value: text}")
    return status


def parse_models(body: object) -> ModelStatus:
    if not isinstance(body, dict) or not isinstance(body.get("data"), list):
        raise ModelsError("expected {data: [...]} from /v1/models")
    loaded, loading, unknown = set(), set(), set()
    for entry in body["data"]:
        if not isinstance(entry, dict) or not isinstance(entry.get("id"), str):
            raise ModelsError("every model needs a text id")
        model_id, value = entry["id"], _status_value(entry)
        if value in _LOADED:
            loaded.add(model_id)
        elif value in _LOADING:
            loading.add(model_id)
        elif value not in _IDLE:
            unknown.add(model_id)
    return ModelStatus(frozenset(loaded), frozenset(loading), frozenset(unknown))


@dataclass(frozen=True)
class WindowCheck:
    go: bool
    reason: str


def check_window(status: ModelStatus, *, model: str = CLEF, declared: bool = False) -> WindowCheck:
    if status.unknown:
        return WindowCheck(False, f"can't tell the state of {', '.join(sorted(status.unknown))}")
    if status.loading:
        return WindowCheck(False, f"{', '.join(sorted(status.loading))} is loading")
    if model in status.loaded:
        return WindowCheck(True, f"{model} is loaded")
    if not status.loaded:
        return WindowCheck(True, "nothing is loaded")
    others = ", ".join(sorted(status.loaded))
    if declared:
        return WindowCheck(True, f"window declared by the owner ({others} is loaded)")
    return WindowCheck(False, f"{others} is loaded and may be in use; waiting")


class ModelLister(Protocol):
    def list_models(self) -> object: ...


def idle_for_clef(models: ModelLister) -> Callable[[], bool]:
    """A ``ready`` check for retries after a swap: Clef loaded, or nothing loaded.

    Strict on purpose: a declared window does not count here. A swap mid-run means
    someone is using the other model now, so the scorer waits for them instead of
    pushing their model out again. An error reading the list counts as "not idle".
    """

    def ready() -> bool:
        try:
            return check_window(parse_models(models.list_models())).go
        except (ModelsError, ValueError, RuntimeError, OSError):
            return False

    return ready

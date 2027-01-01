"""Chapter 5: read /v1/models and decide whether this is a scoring window."""

import json
import threading
from collections.abc import Iterator
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from typing import Any, ClassVar

import pytest

from clef.http import ClefClient
from clef.scoring.window import ModelsError, check_window, parse_models

from .helpers import FIXTURES, load_json
from .scoring_helpers import models_body


def test_parses_router_status_objects() -> None:
    status = parse_models(models_body(clef="loaded", qwen="unloaded", gemma="loading"))
    assert status.loaded == {"clef"}
    assert status.loading == {"gemma"}
    assert status.unknown == frozenset()


def test_plain_string_status_and_missing_status() -> None:
    status = parse_models({"data": [{"id": "clef", "status": "loaded"}, {"id": "solo"}]})
    assert status.loaded == {"clef", "solo"}  # a single-model server lists only what it serves


def test_unknown_status_is_kept_as_unknown() -> None:
    assert parse_models(models_body(qwen="sleeping")).unknown == {"qwen"}


@pytest.mark.parametrize(
    "body", [None, [], {"data": "x"}, {"data": [{"status": "loaded"}]}, {"data": [{"id": 3}]}]
)
def test_bad_shapes_are_refused(body: object) -> None:
    with pytest.raises(ModelsError):
        parse_models(body)


@pytest.mark.parametrize(
    ("status", "declared", "go", "reason"),
    [
        ({"clef": "loaded", "qwen": "unloaded"}, False, True, "clef is loaded"),
        ({"clef": "unloaded", "qwen": "unloaded"}, False, True, "nothing is loaded"),
        ({"clef": "unloaded", "qwen": "loaded"}, False, False, "qwen is loaded"),
        ({"clef": "unloaded", "qwen": "loaded"}, True, True, "declared"),
        ({"clef": "unloaded", "qwen": "loading"}, True, False, "loading"),
        ({"clef": "unloaded", "qwen": "sleeping"}, True, False, "can't tell"),
    ],
)
def test_window_rules(status: dict[str, str], declared: bool, go: bool, reason: str) -> None:
    check = check_window(parse_models(models_body(**status)), declared=declared)
    assert check.go is go
    assert reason in check.reason


class FakeServer(BaseHTTPRequestHandler):
    seen: ClassVar[list[tuple[str, str]]] = []
    body: ClassVar[bytes] = b""

    def do_GET(self) -> None:
        FakeServer.seen.append(("GET", self.path))
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(self.body)))
        self.end_headers()
        self.wfile.write(self.body)

    def do_POST(self) -> None:
        FakeServer.seen.append(("POST", self.path))
        self.send_response(404)
        self.end_headers()

    def log_message(self, format: str, *args: Any) -> None:
        pass


@pytest.fixture
def server() -> Iterator[str]:
    FakeServer.seen = []
    FakeServer.body = json.dumps(models_body(clef="loaded")).encode()
    httpd = ThreadingHTTPServer(("127.0.0.1", 0), FakeServer)
    thread = threading.Thread(target=httpd.serve_forever, daemon=True)
    thread.start()
    try:
        yield f"http://127.0.0.1:{httpd.server_address[1]}"
    finally:
        httpd.shutdown()
        httpd.server_close()


def test_list_models_is_one_get_and_nothing_else(server: str) -> None:
    body = ClefClient(server).list_models()
    assert parse_models(body).loaded == {"clef"}
    assert FakeServer.seen == [("GET", "/v1/models")]


def test_the_real_router_shape_recorded_from_the_server() -> None:
    """fixtures/models/router.json: the shape GET /v1/models really returns (2026-11-23)."""
    body = load_json(FIXTURES / "models" / "router.json")
    status = parse_models(body)
    assert status.loaded == {"qwen3.8-27b"}
    assert status.loading == frozenset()
    assert status.unknown == frozenset()
    assert not check_window(status).go
    assert check_window(status, declared=True).go

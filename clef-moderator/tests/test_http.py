"""The HTTP client against a fake Clef on loopback. No real network."""

import json
import threading
from collections.abc import Iterator
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from typing import Any, ClassVar

import pytest

from clef.client import ResponseError, load_questions
from clef.http import ClefClient, ClefConfigError, ClefHTTPError

from .helpers import FIXTURES, QUESTIONS_V1, load_json, message, response_fixture


class FakeClef(BaseHTTPRequestHandler):
    reply_status: ClassVar[int] = 200
    reply_body: ClassVar[bytes] = b""
    seen: ClassVar[list[tuple[str, dict[str, str], Any]]] = []

    def do_POST(self) -> None:
        length = int(self.headers["Content-Length"])
        body = json.loads(self.rfile.read(length))
        FakeClef.seen.append((self.path, dict(self.headers), body))
        self.send_response(self.reply_status)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(self.reply_body)))
        self.end_headers()
        self.wfile.write(self.reply_body)

    def log_message(self, format: str, *args: Any) -> None:
        pass


@pytest.fixture
def fake_clef() -> Iterator[str]:
    FakeClef.seen = []
    FakeClef.reply_status = 200
    FakeClef.reply_body = json.dumps(response_fixture("nitro-scam")).encode()
    server = ThreadingHTTPServer(("127.0.0.1", 0), FakeClef)
    thread = threading.Thread(target=server.serve_forever, daemon=True)
    thread.start()
    try:
        yield f"http://127.0.0.1:{server.server_address[1]}"
    finally:
        server.shutdown()
        server.server_close()


def test_ask_posts_the_request_and_parses_the_answers(fake_clef: str) -> None:
    client = ClefClient(fake_clef)
    response = client.ask(message("nitro-scam"), load_questions(QUESTIONS_V1))
    assert response.answers["scam"].p_true > 0.9  # type: ignore[union-attr]
    path, headers, body = FakeClef.seen[0]
    assert path == "/v1/systemone"
    assert headers["Content-Type"] == "application/json"
    assert body == load_json(FIXTURES / "requests" / "nitro-scam.request.json")


def test_trailing_slash_in_base_url_is_fine(fake_clef: str) -> None:
    ClefClient(fake_clef + "/").ask("hello", load_questions(QUESTIONS_V1))
    assert FakeClef.seen[0][0] == "/v1/systemone"


def test_a_400_carries_the_server_message(fake_clef: str) -> None:
    FakeClef.reply_status = 400
    FakeClef.reply_body = b'{"error":"questions.topic: \\"instructions\\" must be provided"}'
    with pytest.raises(ClefHTTPError, match=r"400.*instructions") as err:
        ClefClient(fake_clef).ask("hello", load_questions(QUESTIONS_V1))
    assert err.value.status == 400


def test_a_missing_answer_is_refused(fake_clef: str) -> None:
    body = response_fixture("nitro-scam")
    del body["answers"]["severity"]
    FakeClef.reply_body = json.dumps(body).encode()
    with pytest.raises(ResponseError, match="severity"):
        ClefClient(fake_clef).ask("hello", load_questions(QUESTIONS_V1))


def test_a_huge_response_is_refused(fake_clef: str) -> None:
    FakeClef.reply_body = b" " * (ClefClient.MAX_RESPONSE_BYTES + 1)
    with pytest.raises(ResponseError, match="too large"):
        ClefClient(fake_clef).ask("hello", load_questions(QUESTIONS_V1))


def test_not_json_is_refused(fake_clef: str) -> None:
    FakeClef.reply_body = b"<html>router error</html>"
    with pytest.raises(ResponseError, match="JSON"):
        ClefClient(fake_clef).ask("hello", load_questions(QUESTIONS_V1))


@pytest.mark.parametrize(
    "url",
    [
        "ftp://example.test:8000",
        "http://user:secret@example.test:8000",
        "http://example.test:8000/v1",
        "http://example.test:8000?x=1",
        "example.test:8000",
    ],
)
def test_bad_base_urls_are_refused(url: str) -> None:
    with pytest.raises(ClefConfigError):
        ClefClient(url)


def test_from_env_needs_clef_base_url(monkeypatch: pytest.MonkeyPatch) -> None:
    monkeypatch.delenv("CLEF_BASE_URL", raising=False)
    with pytest.raises(ClefConfigError, match="CLEF_BASE_URL"):
        ClefClient.from_env()


def test_from_env_reads_clef_base_url(monkeypatch: pytest.MonkeyPatch) -> None:
    monkeypatch.setenv("CLEF_BASE_URL", "http://127.0.0.1:8000")
    assert ClefClient.from_env().base_url == "http://127.0.0.1:8000"

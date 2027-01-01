"""The clef-ask command's output, from recorded responses."""

import pytest

from clef.__main__ import main, render
from clef.client import parse_response

from .helpers import QUESTIONS_V1, response_fixture


def test_render_shows_one_line_per_question() -> None:
    text = render(parse_response(response_fixture("trash-talk")))
    assert text.splitlines() == [
        "scam      noul    p(yes)=0.005",
        "topic     choice  off_topic (98%)  confidence=0.95",
        "severity  score   2.20 of 0-3  most likely: high (46%)  confidence=0.20",
    ]


def test_main_without_base_url_exits_with_a_hint(
    monkeypatch: pytest.MonkeyPatch, capsys: pytest.CaptureFixture[str]
) -> None:
    monkeypatch.delenv("CLEF_BASE_URL", raising=False)
    assert main(["hello"]) == 2
    assert "CLEF_BASE_URL" in capsys.readouterr().err


def test_render_shortens_long_v2_level_labels() -> None:
    body = response_fixture("trash-talk")
    body["answers"]["severity"]["legend"]["3"] = "high: threats of violence, hate against a group"
    line = render(parse_response(body)).splitlines()[2]
    assert "most likely: high (46%)" in line
    assert "threats" not in line


def test_main_sends_the_channel_topic_in_the_state(
    monkeypatch: pytest.MonkeyPatch, capsys: pytest.CaptureFixture[str]
) -> None:
    sent: list[str] = []

    def fake_ask(self: object, state: str, questions: object) -> object:
        sent.append(state)
        return parse_response(response_fixture("trash-talk"))

    monkeypatch.setenv("CLEF_BASE_URL", "http://127.0.0.1:9")
    monkeypatch.setattr("clef.http.ClefClient.ask", fake_ask)
    assert main(["--channel-topic", "gaming", "--questions", str(QUESTIONS_V1), "gg"]) == 0
    assert sent == ["Channel topic: gaming\nMessage: gg"]

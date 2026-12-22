"""Chapter 6: ``clef-eval`` report, tune, split and run (run uses a loopback fake Clef)."""

from __future__ import annotations

import json
import threading
from collections.abc import Iterator
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path
from typing import Any, ClassVar

import pytest

from clef.eval.__main__ import main
from clef.eval.results import load_results
from clef.policy import load_policy

from .fake_router import generic_answers
from .helpers import MESSAGE_SET, POLICY_V2, POLICY_V3, RESULTS_V2, SPLIT_V1, load_json
from .scoring_helpers import recorded_answers, synthetic


def test_report_prints_the_table(capsys: pytest.CaptureFixture[str]) -> None:
    args = ["report", "--results", str(RESULTS_V2), "--split", str(SPLIT_V1)]
    assert main([*args, "--policy", str(POLICY_V2), "--tuned", str(POLICY_V3)]) == 0
    out = capsys.readouterr().out
    assert "## Per category: start (v2)" in out
    assert "## Per category: tuned (v3)" in out


def test_tune_writes_a_v3_policy_and_refuses_to_overwrite(
    tmp_path: Path, capsys: pytest.CaptureFixture[str]
) -> None:
    out = tmp_path / "v3.json"
    args = [
        "tune",
        "--results", str(RESULTS_V2),
        "--split", str(SPLIT_V1),
        "--policy", str(POLICY_V2),
        "--out", str(out),
    ]  # fmt: skip
    assert main(args) == 0
    assert load_policy(out) == load_policy(POLICY_V3)
    doc = load_json(out)
    assert doc["version"] == 3
    assert doc["tuning"]["split"] == SPLIT_V1.name
    assert doc["tuning"]["results"] == RESULTS_V2.name
    assert main(args) == 1
    assert "exists" in capsys.readouterr().err


def test_split_writes_the_committed_file(tmp_path: Path) -> None:
    out = tmp_path / "split.json"
    assert main(["split", "--set", str(MESSAGE_SET), "--out", str(out)]) == 0
    assert out.read_text(encoding="utf-8") == SPLIT_V1.read_text(encoding="utf-8")


class ReplayClef(BaseHTTPRequestHandler):
    """Answers /v1/systemone with the real recorded answer for the message in the state."""

    by_text: ClassVar[dict[str, dict[str, Any]]] = {}

    def do_POST(self) -> None:
        body = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
        if "\nMessage: " not in body["state"]:  # the warm-up request
            reply = json.dumps(generic_answers(body)).encode()
        else:
            message = body["state"].split("\nMessage: ", 1)[1]
            reply = json.dumps(ReplayClef.by_text[message]).encode()
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(reply)))
        self.end_headers()
        self.wfile.write(reply)

    def log_message(self, format: str, *args: Any) -> None:
        pass


@pytest.fixture
def replay_clef(monkeypatch: pytest.MonkeyPatch) -> Iterator[str]:
    answers = recorded_answers()
    ReplayClef.by_text = {" ".join(m.text.split()): answers[sid] for sid, m in synthetic().items()}
    server = ThreadingHTTPServer(("127.0.0.1", 0), ReplayClef)
    threading.Thread(target=server.serve_forever, daemon=True).start()
    url = f"http://127.0.0.1:{server.server_address[1]}"
    monkeypatch.setenv("CLEF_BASE_URL", url)
    try:
        yield url
    finally:
        server.shutdown()
        server.server_close()


def test_run_scores_the_set_via_clef_base_url_then_reports(
    replay_clef: str, tmp_path: Path, capsys: pytest.CaptureFixture[str]
) -> None:
    out = tmp_path / "results.jsonl"
    args = ["run", "--out", str(out), "--split", str(SPLIT_V1), "--policy", str(POLICY_V3)]
    assert main(args) == 0
    rows = load_results(out)
    assert len(rows) == 38
    assert all(r.response is not None for r in rows)
    text = out.read_text(encoding="utf-8")
    assert synthetic()["sc-01"].text not in text  # ids and scores only
    assert "## Per category" in capsys.readouterr().out


def test_run_without_clef_base_url_exits_2(
    monkeypatch: pytest.MonkeyPatch, tmp_path: Path, capsys: pytest.CaptureFixture[str]
) -> None:
    monkeypatch.delenv("CLEF_BASE_URL", raising=False)
    assert main(["run", "--out", str(tmp_path / "r.jsonl")]) == 2
    assert "CLEF_BASE_URL" in capsys.readouterr().err


def test_the_bot_now_uses_the_tuned_policy() -> None:
    from clef.bot.__main__ import POLICY

    assert POLICY.name == "v3.json"

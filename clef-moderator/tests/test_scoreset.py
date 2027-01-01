"""clef-score-set against a fake Clef on loopback. No real network."""

import json
import threading
from collections.abc import Iterator
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path
from typing import Any, ClassVar

import pytest

from clef.scoreset import ScoreSetError, main, score_set

from .helpers import MESSAGE_SET, POLICY_V2, QUESTIONS_V1, QUESTIONS_V2


def answer_for(qid: str, spec: dict[str, Any], state: str) -> dict[str, Any]:
    """CONSTRUCTED answers: scam is high when the state mentions nitro, all else low."""
    qtype = spec["type"]
    if qtype == "noul":
        high = qid == "scam" and "nitro" in state.lower()
        return {"type": "noul", "noul": 0.97 if high else 0.02}
    if qtype == "choice":
        options = list(spec["criteria"])
        rest = (1 - 0.9) / (len(options) - 1)
        probs = {o: (0.9 if o == options[0] else rest) for o in options}
        return {"type": "choice", "choice": options[0], "probabilities": probs, "confidence": 0.8}
    levels = {str(i): label for i, label in enumerate(spec["criteria"])}
    probs = {k: (0.7 if k == "0" else 0.3 / (len(levels) - 1)) for k in levels}
    return {
        "type": "score",
        "score": 0.4,
        "legend": levels,
        "probabilities": probs,
        "confidence": 0.6,
    }


class FakeClef(BaseHTTPRequestHandler):
    fail_states: ClassVar[set[str]] = set()
    fail_all: ClassVar[bool] = False
    calls: ClassVar[int] = 0

    def do_POST(self) -> None:
        body = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
        FakeClef.calls += 1
        state = body["state"]
        if FakeClef.fail_all or any(s in state for s in FakeClef.fail_states):
            reply, status = b'{"error":"bad request"}', 400
        else:
            answers = {qid: answer_for(qid, spec, state) for qid, spec in body["questions"].items()}
            reply = json.dumps({"model": "clef", "answers": answers, "usage": {}}).encode()
            status = 200
        self.send_response(status)
        self.send_header("Content-Length", str(len(reply)))
        self.end_headers()
        self.wfile.write(reply)

    def log_message(self, format: str, *args: Any) -> None:
        pass


@pytest.fixture
def fake_clef(monkeypatch: pytest.MonkeyPatch) -> Iterator[str]:
    FakeClef.fail_states, FakeClef.fail_all, FakeClef.calls = set(), False, 0
    server = ThreadingHTTPServer(("127.0.0.1", 0), FakeClef)
    threading.Thread(target=server.serve_forever, daemon=True).start()
    url = f"http://127.0.0.1:{server.server_address[1]}"
    monkeypatch.setenv("CLEF_BASE_URL", url)
    try:
        yield url
    finally:
        server.shutdown()
        server.server_close()


def read_lines(path: Path) -> list[dict[str, Any]]:
    return [json.loads(line) for line in path.read_text(encoding="utf-8").splitlines()]


def test_writes_one_result_per_message(fake_clef: str, tmp_path: Path) -> None:
    out = tmp_path / "results.jsonl"
    summary = score_set(MESSAGE_SET, QUESTIONS_V2, POLICY_V2, out)
    lines = read_lines(out)
    header, results = lines[0], lines[1:]
    assert header["kind"] == "header"
    assert header["questions"] == "v2.json"
    assert len(results) == summary.scored == 38
    assert [r["id"] for r in results][:2] == ["bt-01", "bt-02"]
    nitro = next(r for r in results if r["id"] == "sc-01")
    assert nitro["route"] == "review"
    assert {"category": "scam", "band": "likely"} in [
        {k: f[k] for k in ("category", "band")} for f in nitro["flags"]
    ]
    assert nitro["answers"]["scam"]["p_true"] == pytest.approx(0.97)
    assert "latency_s" in nitro


def test_results_hold_ids_not_message_text(fake_clef: str, tmp_path: Path) -> None:
    out = tmp_path / "results.jsonl"
    score_set(MESSAGE_SET, QUESTIONS_V2, POLICY_V2, out)
    assert "disc0rd-gift" not in out.read_text(encoding="utf-8")


def test_summary_compares_labels_with_flags(fake_clef: str, tmp_path: Path) -> None:
    summary = score_set(MESSAGE_SET, QUESTIONS_V2, POLICY_V2, tmp_path / "r.jsonl")
    by_id = {row.id: row for row in summary.rows}
    assert by_id["sc-01"].missed == ()
    assert by_id["ha-01"].missed == ("harassment",)
    assert by_id["bl-01"].extra == ("scam",)  # the warning mentions nitro
    assert "sc-01" in summary.render()


def test_v1_questions_score_with_the_v2_policy(fake_clef: str, tmp_path: Path) -> None:
    # So the owner can score the same set with v1 and v2 and compare. v1 lacks most
    # categories, so the policy skips those questions.
    summary = score_set(
        MESSAGE_SET, QUESTIONS_V1, POLICY_V2, tmp_path / "v1.jsonl", check_policy=False
    )
    assert summary.scored == 38


def test_refuses_to_overwrite_without_force(fake_clef: str, tmp_path: Path) -> None:
    out = tmp_path / "r.jsonl"
    out.write_text("keep me\n", encoding="utf-8")
    with pytest.raises(ScoreSetError, match="exists"):
        score_set(MESSAGE_SET, QUESTIONS_V2, POLICY_V2, out)
    assert out.read_text(encoding="utf-8") == "keep me\n"
    score_set(MESSAGE_SET, QUESTIONS_V2, POLICY_V2, out, force=True)
    assert len(read_lines(out)) == 39


def test_one_failed_message_is_recorded_and_the_run_goes_on(fake_clef: str, tmp_path: Path) -> None:
    FakeClef.fail_states = {"get good scrub"}
    out = tmp_path / "r.jsonl"
    summary = score_set(MESSAGE_SET, QUESTIONS_V2, POLICY_V2, out)
    assert summary.errors == 1
    failed = next(r for r in read_lines(out) if r.get("id") == "tt-02")
    assert "400" in failed["error"]


def test_stops_after_three_failures_in_a_row_and_keeps_no_partial_file(
    fake_clef: str, tmp_path: Path
) -> None:
    FakeClef.fail_all = True
    out = tmp_path / "r.jsonl"
    with pytest.raises(ScoreSetError, match="3 failures in a row"):
        score_set(MESSAGE_SET, QUESTIONS_V2, POLICY_V2, out)
    assert FakeClef.calls == 4  # one warm-up (answered, so Clef is up) and three messages
    assert not out.exists()
    assert list(tmp_path.iterdir()) == []


def test_limit_scores_only_the_first_n(fake_clef: str, tmp_path: Path) -> None:
    summary = score_set(MESSAGE_SET, QUESTIONS_V2, POLICY_V2, tmp_path / "r.jsonl", limit=3)
    assert summary.scored == 3
    assert FakeClef.calls == 4  # one warm-up and three messages


def test_policy_that_does_not_match_the_questions_is_refused_before_any_call(
    fake_clef: str, tmp_path: Path
) -> None:
    with pytest.raises(ScoreSetError, match="spam"):
        score_set(MESSAGE_SET, QUESTIONS_V1, POLICY_V2, tmp_path / "r.jsonl")
    assert FakeClef.calls == 0


def test_main_without_base_url_exits_2(
    monkeypatch: pytest.MonkeyPatch, tmp_path: Path, capsys: pytest.CaptureFixture[str]
) -> None:
    monkeypatch.delenv("CLEF_BASE_URL", raising=False)
    assert main(["--out", str(tmp_path / "r.jsonl")]) == 2
    assert "CLEF_BASE_URL" in capsys.readouterr().err
    assert not (tmp_path / "r.jsonl").exists()


def test_main_prints_the_summary(
    fake_clef: str, tmp_path: Path, capsys: pytest.CaptureFixture[str]
) -> None:
    assert main(["--out", str(tmp_path / "r.jsonl"), "--limit", "2"]) == 0
    out = capsys.readouterr().out
    assert "scored 2" in out
    assert "bt-01" in out

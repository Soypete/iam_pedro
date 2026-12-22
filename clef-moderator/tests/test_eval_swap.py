"""Chapter 6: an eval run survives Clef being swapped out, and a partial report says so.

The live run on 2026-11-25 lost 13 of 38 messages to swaps and still printed
rates over the other 25. Now ``clef-eval run`` warms Clef up and retries each
message, and ``report`` refuses to print rates over a partial set unless asked.
"""

from __future__ import annotations

import json
from pathlib import Path
from typing import Any

import pytest

import clef.eval.__main__ as cli
from clef.eval.report import PartialReportError, build_report, render_markdown
from clef.eval.results import load_results
from clef.eval.split import load_split
from clef.policy import load_policy
from clef.retry import RetryPolicy

from .fake_router import FakeRouter, fake_router, generic_answers
from .helpers import POLICY_V2, POLICY_V3, RESULTS_V2, SPLIT_V1
from .scoring_helpers import recorded_answers, synthetic

FAST = RetryPolicy(attempts=5, base_delay_s=0.0, max_delay_s=0.0, window_wait_s=0.5, poll_s=0.01)


def replay(body: dict[str, Any]) -> dict[str, Any]:
    message = body["state"].split("\nMessage: ", 1)[-1]
    by_text = {" ".join(m.text.split()): sid for sid, m in synthetic().items()}
    sid = by_text.get(message)
    return recorded_answers()[sid] if sid else generic_answers(body)


@pytest.fixture
def fast(monkeypatch: pytest.MonkeyPatch) -> None:
    monkeypatch.setattr(cli, "RETRY", FAST)
    monkeypatch.setattr(cli, "CLIENT_TIMEOUT_S", 0.2)
    monkeypatch.setattr(cli, "WARM_UP_S", 5.0)


def test_run_scores_all_38_through_swaps(
    fast: None, monkeypatch: pytest.MonkeyPatch, tmp_path: Path, capsys: pytest.CaptureFixture[str]
) -> None:
    # warm-up finds Clef unloaded; message 2 is hit by a timeout and a "not running"
    script = ["not_running", "ok", "ok", "timeout", "not_running", "ok"]
    out = tmp_path / "r.jsonl"
    with fake_router(script, answer=replay, qwen_polls_after_swap=2) as url:
        monkeypatch.setenv("CLEF_BASE_URL", url)
        assert cli.main(["run", "--out", str(out), "--policy", str(POLICY_V3)]) == 0
    rows = load_results(out)
    assert len(rows) == 38
    assert all(r.response is not None for r in rows)
    assert FakeRouter.gets > 0  # the idle window was re-checked before retrying
    text = capsys.readouterr().out
    assert "scored 38, errors 0" in text
    assert "PARTIAL" not in text


def _partial_results(tmp_path: Path, failed: int) -> Path:
    lines = RESULTS_V2.read_text(encoding="utf-8").splitlines()
    out = []
    for n, line in enumerate(lines):
        row = json.loads(line)
        if row["kind"] == "result" and n <= failed:
            row = {k: row[k] for k in ("kind", "id", "slice", "labels")} | {
                "error": "Clef was swapped out 5 times in a row",
                "attempts": 5,
            }
        out.append(json.dumps(row))
    path = tmp_path / "partial.jsonl"
    path.write_text("\n".join(out) + "\n", encoding="utf-8")
    return path


def test_a_partial_report_is_refused(tmp_path: Path) -> None:
    report = build_report(
        load_results(_partial_results(tmp_path, 13)),
        load_split(SPLIT_V1),
        load_policy(POLICY_V2),
        load_policy(POLICY_V3),
    )
    with pytest.raises(PartialReportError, match="13 of 38"):
        render_markdown(report)
    text = render_markdown(report, allow_partial=True)
    assert "PARTIAL: 13 of 38 messages failed to score" in text
    assert "rates below leave them out" in text


def test_report_cli_refuses_then_labels(tmp_path: Path, capsys: pytest.CaptureFixture[str]) -> None:
    results = str(_partial_results(tmp_path, 13))
    assert cli.main(["report", "--results", results]) == 1
    assert "--allow-partial" in capsys.readouterr().err
    assert cli.main(["report", "--results", results, "--allow-partial"]) == 0
    assert "PARTIAL: 13 of 38" in capsys.readouterr().out


def test_tune_refuses_partial_results(tmp_path: Path, capsys: pytest.CaptureFixture[str]) -> None:
    out = tmp_path / "v3.json"
    results = str(_partial_results(tmp_path, 3))
    assert cli.main(["tune", "--results", results, "--out", str(out)]) == 1
    assert not out.exists()
    assert "3 of 38" in capsys.readouterr().err


def test_run_with_failures_writes_results_but_refuses_rates(
    fast: None, monkeypatch: pytest.MonkeyPatch, tmp_path: Path, capsys: pytest.CaptureFixture[str]
) -> None:
    monkeypatch.setattr(cli, "RETRY", RetryPolicy(attempts=1, base_delay_s=0.0, poll_s=0.01))
    out = tmp_path / "r.jsonl"
    with fake_router(["ok", "not_running"], answer=replay) as url:  # warm-up, then message 1 fails
        monkeypatch.setenv("CLEF_BASE_URL", url)
        assert cli.main(["run", "--out", str(out)]) == 1
    assert out.exists()
    captured = capsys.readouterr()
    assert "scored 37, errors 1" in captured.out
    assert "1 of 38 messages failed" in captured.err

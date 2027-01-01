"""``clef-score-set``: score the synthetic message set and write the results to a file.

    CLEF_BASE_URL=http://<your-llama-server>:8000 \\
        uv run --frozen clef-score-set --out results/v2.jsonl

Run it in an idle window: the first call loads Clef. Messages are scored one at a
time, in file order. The results file holds message ids and scores, not text.
"""

from __future__ import annotations

import argparse
import json
import os
import sys
import tempfile
import time
from collections.abc import Callable, Sequence
from dataclasses import asdict, dataclass, replace
from datetime import UTC, datetime
from pathlib import Path
from typing import Any

from .client import QuestionError, ResponseError, load_questions
from .http import DEFAULT_RETRY, ClefClient, ClefConfigError, ClefHTTPError
from .messageset import MessageSetError, load_message_set
from .policy import CATEGORIES, Decision, PolicyError, decide, load_policy
from .retry import ClefSwapError, ClefWarmUpError, RetryPolicy
from .state import format_state

ROOT = Path(__file__).resolve().parents[2]
MAX_FAILURES_IN_A_ROW = 3
MAX_MESSAGES = 500


class ScoreSetError(RuntimeError):
    """The run was refused or stopped."""


@dataclass(frozen=True)
class RowSummary:
    id: str
    labels: tuple[str, ...]
    route: str
    flags: tuple[str, ...]
    """Flagged categories, "off_topic" and "severity", most urgent first."""
    missed: tuple[str, ...]
    """Labels the policy did not flag."""
    extra: tuple[str, ...]
    """Flagged categories the labels do not have ("severity" is not counted)."""
    error: str = ""


@dataclass(frozen=True)
class Summary:
    rows: tuple[RowSummary, ...]

    @property
    def scored(self) -> int:
        return sum(1 for r in self.rows if not r.error)

    @property
    def errors(self) -> int:
        return sum(1 for r in self.rows if r.error)

    def render(self) -> str:
        routes: dict[str, int] = {}
        for row in self.rows:
            if not row.error:
                routes[row.route] = routes.get(row.route, 0) + 1
        counts = ", ".join(f"{k} {v}" for k, v in sorted(routes.items()))
        lines = [f"scored {self.scored}, errors {self.errors}; routes: {counts or 'none'}"]
        lines.append(f"{'id':<7} {'route':<10} {'flags':<34} {'labels':<20} check")
        for row in self.rows:
            if row.error:
                lines.append(f"{row.id:<7} ERROR      {row.error}")
                continue
            check = "ok"
            if row.missed or row.extra:
                parts = []
                if row.missed:
                    parts.append("missed " + ",".join(row.missed))
                if row.extra:
                    parts.append("extra " + ",".join(row.extra))
                check = "; ".join(parts)
            lines.append(
                f"{row.id:<7} {row.route:<10} {','.join(row.flags) or '-':<34} "
                f"{','.join(row.labels) or '-':<20} {check}"
            )
        return "\n".join(lines)


def _compare(labels: tuple[str, ...], decision: Decision) -> tuple[tuple[str, ...], ...]:
    flagged = {f.category for f in decision.flags}
    missed = tuple(c for c in CATEGORIES if c in labels and c not in flagged)
    extra = tuple(c for c in CATEGORIES if c in flagged and c not in labels)
    return missed, extra


def _result_line(message_id: str, slice_: str, labels: tuple[str, ...]) -> dict[str, Any]:
    return {"kind": "result", "id": message_id, "slice": slice_, "labels": list(labels)}


def score_set(
    set_path: Path,
    questions_path: Path,
    policy_path: Path,
    out: Path,
    *,
    force: bool = False,
    limit: int | None = None,
    check_policy: bool = True,
    client: ClefClient | None = None,
    retry: RetryPolicy = DEFAULT_RETRY,
    ready: Callable[[], bool] | None = None,
    warm_up_s: float | None = 180.0,
) -> Summary:
    """Score every message, write a JSONL results file, return a summary.

    Everything that can be checked offline is checked before the first call. The
    file is written to a temporary name and renamed at the end, so a stopped run
    leaves no partial file.

    Clef may share the GPU with other models and be swapped out mid-run (see
    ``clef.retry``). So the run first warms Clef up (up to ``warm_up_s`` seconds;
    ``None`` skips it), and each message is retried on a swap. ``ready`` (optional)
    says whether the server is idle again; if it stays busy, the run stops.
    """
    try:
        messages = load_message_set(set_path)
        questions = load_questions(questions_path)
        policy = load_policy(policy_path)
        if check_policy:
            policy.check_against(questions)
    except (MessageSetError, QuestionError, PolicyError) as err:
        raise ScoreSetError(str(err)) from err
    if limit is not None:
        messages = messages[: max(limit, 0)]
    if len(messages) > MAX_MESSAGES:
        raise ScoreSetError(f"refusing more than {MAX_MESSAGES} messages in one run")
    if out.exists() and not force:
        raise ScoreSetError(f"{out} exists; pass --force to replace it")
    client = client or ClefClient.from_env()
    warmed: float | None = None
    if warm_up_s is not None:
        try:
            warmed = client.warm_up(deadline_s=warm_up_s, poll_s=retry.poll_s)
        except ClefWarmUpError as err:
            raise ScoreSetError(f"{err}; try again in an idle window") from err

    out.parent.mkdir(parents=True, exist_ok=True)
    handle = tempfile.NamedTemporaryFile(  # noqa: SIM115 - closed in finally
        "w", encoding="utf-8", dir=out.parent, prefix=f".{out.name}.", delete=False
    )
    rows: list[RowSummary] = []
    done = False
    try:
        header = {
            "kind": "header",
            "set": set_path.name,
            "questions": questions_path.name,
            "policy": policy_path.name,
            "started_at": datetime.now(UTC).isoformat(timespec="seconds"),
            "messages": len(messages),
            "warm_up_s": None if warmed is None else round(warmed, 1),
        }
        handle.write(json.dumps(header) + "\n")
        failures_in_a_row = 0
        for message in messages:
            line = _result_line(message.id, message.slice, message.labels)
            started = time.monotonic()
            try:
                response, attempts = client.ask_retrying(
                    format_state(message.text, message.channel_topic), questions, retry, ready=ready
                )
            except ClefSwapError as err:
                if err.window_closed:
                    raise ScoreSetError(f"stopped at {message.id}: {err}") from err
                failures_in_a_row += 1
                line |= {
                    "error": str(err),
                    "attempts": err.attempts,
                    "latency_s": round(time.monotonic() - started, 3),
                }
                handle.write(json.dumps(line) + "\n")
                rows.append(RowSummary(message.id, message.labels, "", (), (), (), str(err)))
                if failures_in_a_row >= MAX_FAILURES_IN_A_ROW:
                    raise ScoreSetError(
                        f"stopped after {MAX_FAILURES_IN_A_ROW} failures in a row; last: {err}"
                    ) from err
                continue
            except (ClefHTTPError, ResponseError, OSError) as err:
                failures_in_a_row += 1
                line |= {
                    "error": str(err),
                    "attempts": 1,
                    "latency_s": round(time.monotonic() - started, 3),
                }
                handle.write(json.dumps(line) + "\n")
                rows.append(RowSummary(message.id, message.labels, "", (), (), (), str(err)))
                if failures_in_a_row >= MAX_FAILURES_IN_A_ROW:
                    raise ScoreSetError(
                        f"stopped after {MAX_FAILURES_IN_A_ROW} failures in a row; last: {err}"
                    ) from err
                continue
            failures_in_a_row = 0
            decision = decide(response, policy)
            missed, extra = _compare(message.labels, decision)
            line |= {
                "route": decision.route.value,
                "flags": [
                    {"category": f.category, "band": f.band.value, "value": f.value}
                    for f in decision.flags
                ],
                "answers": {qid: asdict(a) for qid, a in response.answers.items()},
                "attempts": attempts,
                "latency_s": round(time.monotonic() - started, 3),
            }
            handle.write(json.dumps(line) + "\n")
            rows.append(
                RowSummary(
                    id=message.id,
                    labels=message.labels,
                    route=decision.route.value,
                    flags=tuple(f.category for f in decision.flags),
                    missed=missed,
                    extra=extra,
                )
            )
        handle.close()
        os.replace(handle.name, out)
        done = True
    finally:
        if not done:
            handle.close()
            Path(handle.name).unlink(missing_ok=True)
    return Summary(tuple(rows))


def main(argv: Sequence[str] | None = None) -> int:
    parser = argparse.ArgumentParser(prog="clef-score-set", description=__doc__)
    parser.add_argument("--set", type=Path, default=ROOT / "fixtures/messageset/v1.jsonl")
    parser.add_argument("--questions", type=Path, default=ROOT / "questions/v2.json")
    parser.add_argument("--policy", type=Path, default=ROOT / "policy/v2.json")
    parser.add_argument("--out", type=Path, required=True, help="results file (JSON Lines)")
    parser.add_argument("--force", action="store_true", help="replace an existing results file")
    parser.add_argument("--limit", type=int, help="score only the first N messages")
    parser.add_argument(
        "--attempts", type=int, default=DEFAULT_RETRY.attempts, help="tries per message on a swap"
    )
    parser.add_argument(
        "--no-policy-check",
        action="store_true",
        help="allow a question file that lacks some policy questions (to compare v1)",
    )
    args = parser.parse_args(argv)
    try:
        summary = score_set(
            args.set,
            args.questions,
            args.policy,
            args.out,
            force=args.force,
            limit=args.limit,
            check_policy=not args.no_policy_check,
            retry=replace(DEFAULT_RETRY, attempts=max(args.attempts, 1)),
        )
    except ClefConfigError as err:
        print(f"clef-score-set: {err}", file=sys.stderr)
        return 2
    except ScoreSetError as err:
        print(f"clef-score-set: {err}", file=sys.stderr)
        return 1
    print(summary.render())
    print(f"wrote {args.out}")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())

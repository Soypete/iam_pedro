"""``clef-eval``: measure the questions and thresholds on the synthetic set.

    uv run --frozen clef-eval report                 # recorded results, v2 vs v3 policy
    uv run --frozen clef-eval tune --out policy/v3.json --force
    uv run --frozen clef-eval split --out eval/split-v1.json
    CLEF_BASE_URL=http://<your-llama-server>:8000 \\
        uv run --frozen clef-eval run --out results/v3.jsonl   # score now, then report

``run`` calls Clef once per message, in an idle window (see Chapter 5). It warms
Clef up first and retries a message when Clef is swapped out, waiting until Clef
or nothing is loaded (``clef.retry``, ``idle_for_clef``). Results files hold ids,
labels and scores, never message text.

If any message failed to score, ``report`` (and ``run``) refuse to print rates,
and ``tune`` refuses to choose thresholds, unless you pass ``--allow-partial``:
rates over 25 of 38 messages look complete but describe a different set.
"""

from __future__ import annotations

import argparse
import json
import sys
from collections.abc import Sequence
from pathlib import Path

from ..http import DEFAULT_RETRY, ClefClient, ClefConfigError
from ..messageset import load_message_set
from ..policy import load_policy, policy_doc
from ..scoreset import ScoreSetError, score_set
from ..scoring.window import idle_for_clef
from .report import PartialReportError, build_report, partial_note, render_markdown
from .results import load_results
from .split import load_split, make_split, split_doc
from .tune import tune_from_split

ROOT = Path(__file__).resolve().parents[3]
SET = ROOT / "fixtures" / "messageset" / "v1.jsonl"
RESULTS = ROOT / "fixtures" / "results" / "v2.jsonl"
SPLIT = ROOT / "eval" / "split-v1.json"
QUESTIONS = ROOT / "questions" / "v2.json"
POLICY_START = ROOT / "policy" / "v2.json"
POLICY_TUNED = ROOT / "policy" / "v3.json"
RETRY = DEFAULT_RETRY
CLIENT_TIMEOUT_S = 180.0
WARM_UP_S = 180.0


def _write_new(path: Path, text: str, force: bool) -> None:
    if path.exists() and not force:
        raise FileExistsError(f"{path} exists; pass --force to replace it")
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text(text, encoding="utf-8")


def _report(
    results: Path, split: Path, start: Path, tuned: Path, *, allow_partial: bool = False
) -> str:
    report = build_report(
        load_results(results), load_split(split), load_policy(start), load_policy(tuned)
    )
    return render_markdown(report, allow_partial=allow_partial)


PARTIAL_HELP = "go on even if some messages failed to score; rates are labelled partial"


def main(argv: Sequence[str] | None = None) -> int:
    parser = argparse.ArgumentParser(prog="clef-eval", description=__doc__)
    sub = parser.add_subparsers(dest="command", required=True)

    report = sub.add_parser("report", help="print the table for a results file")
    report.add_argument("--allow-partial", action="store_true", help=PARTIAL_HELP)
    report.add_argument("--results", type=Path, default=RESULTS)
    report.add_argument("--split", type=Path, default=SPLIT)
    report.add_argument("--policy", type=Path, default=POLICY_START)
    report.add_argument("--tuned", type=Path, default=POLICY_TUNED)

    tune = sub.add_parser("tune", help="choose thresholds on the tune split, write a v3 policy")
    tune.add_argument("--allow-partial", action="store_true", help=PARTIAL_HELP)
    tune.add_argument("--results", type=Path, default=RESULTS)
    tune.add_argument("--split", type=Path, default=SPLIT)
    tune.add_argument("--policy", type=Path, default=POLICY_START)
    tune.add_argument("--out", type=Path, required=True)
    tune.add_argument("--force", action="store_true")

    split = sub.add_parser("split", help="write the tune/holdout split for a set")
    split.add_argument("--set", type=Path, default=SET)
    split.add_argument("--out", type=Path, required=True)
    split.add_argument("--force", action="store_true")

    run = sub.add_parser("run", help="score the set via CLEF_BASE_URL, then report")
    run.add_argument("--allow-partial", action="store_true", help=PARTIAL_HELP)
    run.add_argument("--set", type=Path, default=SET)
    run.add_argument("--questions", type=Path, default=QUESTIONS)
    run.add_argument("--split", type=Path, default=SPLIT)
    run.add_argument("--policy", type=Path, default=POLICY_TUNED)
    run.add_argument("--out", type=Path, required=True)
    run.add_argument("--force", action="store_true")

    args = parser.parse_args(argv)
    try:
        if args.command == "report":
            text = _report(
                args.results, args.split, args.policy, args.tuned, allow_partial=args.allow_partial
            )
            print(text, end="")
        elif args.command == "tune":
            start = load_policy(args.policy)
            rows = load_results(args.results)
            errors = sum(1 for r in rows if r.response is None)
            if errors and not args.allow_partial:
                raise PartialReportError(
                    f"{partial_note(errors, len(rows))}; refusing to tune on the rest"
                    " (pass --allow-partial to go on)"
                )
            tuned, changes = tune_from_split(start, rows, load_split(args.split))
            doc = policy_doc(
                tuned,
                version=3,
                _note="Chosen by clef-eval tune on the tune split only; see the Chapter 6 notes.",
                tuning={
                    "from": args.policy.name,
                    "results": args.results.name,
                    "split": args.split.name,
                    "changes": [
                        {
                            "category": c.category,
                            "before": c.before,
                            "after": c.after,
                            "reason": c.reason,
                        }
                        for c in changes
                    ],
                },
            )
            _write_new(args.out, json.dumps(doc, indent=2) + "\n", args.force)
            for c in changes:
                print(f"{c.category}: {c.before:.2f} -> {c.after:.2f}, {c.reason}")
            print(f"wrote {args.out}")
        elif args.command == "split":
            messages = load_message_set(args.set)
            text = json.dumps(split_doc(make_split(messages), args.set.name), indent=2) + "\n"
            _write_new(args.out, text, args.force)
            print(f"wrote {args.out}")
        else:
            client = ClefClient.from_env(timeout=CLIENT_TIMEOUT_S)
            summary = score_set(
                args.set,
                args.questions,
                args.policy,
                args.out,
                force=args.force,
                client=client,
                retry=RETRY,
                ready=idle_for_clef(client),
                warm_up_s=WARM_UP_S,
            )
            print(f"scored {summary.scored}, errors {summary.errors}; wrote {args.out}")
            text = _report(
                args.out, args.split, POLICY_START, args.policy, allow_partial=args.allow_partial
            )
            print(text, end="")
    except ClefConfigError as err:
        print(f"clef-eval: {err}", file=sys.stderr)
        return 2
    except (FileExistsError, ScoreSetError, ValueError, OSError) as err:
        print(f"clef-eval: {err}", file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    raise SystemExit(main())

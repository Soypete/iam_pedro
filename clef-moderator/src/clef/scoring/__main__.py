"""``clef-score-queue``: score the queue once, now, and exit.

    CLEF_BASE_URL=http://<your-llama-server>:8000 \\
        uv run --frozen clef-score-queue --config bot.json [--window]

Without ``--window`` it scores only if Clef is loaded or nothing is. With
``--window`` you declare that the loaded model is idle, so Clef may be loaded in
its place (the router swaps it; nothing is unloaded by this tool). Cards for new
flags are posted by the running bot on its next tick.
"""

from __future__ import annotations

import argparse
import asyncio
import sys
from collections.abc import Sequence
from pathlib import Path

from ..bot.__main__ import POLICY, QUESTIONS
from ..bot.config import ConfigError, load_config
from ..client import load_questions
from ..db import connect
from ..http import ClefClient, ClefConfigError
from ..policy import load_policy
from ..review.store import ReviewStore
from .queue import ScoreLog, SqliteQueue
from .scorer import Scorer


def main(argv: Sequence[str] | None = None) -> int:
    parser = argparse.ArgumentParser(prog="clef-score-queue", description=__doc__)
    parser.add_argument("--config", type=Path, required=True)
    parser.add_argument(
        "--window", action="store_true", help="declare a window: the loaded model is idle"
    )
    args = parser.parse_args(argv)
    try:
        config = load_config(args.config)
        client = ClefClient.from_env()
    except (ConfigError, ClefConfigError, OSError) as err:
        print(f"clef-score-queue: {err}", file=sys.stderr)
        return 2
    conn = connect(config.database)
    try:
        queue = SqliteQueue(conn, max_size=config.max_queue)
        scorer = Scorer(
            queue,
            ReviewStore(config.database, conn),
            ScoreLog(conn),
            client,
            client,
            load_questions(QUESTIONS),
            load_policy(POLICY),
            max_jobs=config.scoring.max_jobs_per_window,
        )
        report = asyncio.run(scorer.run_window(declared=args.window))
        print(report.render())
        print(f"queue now holds {queue.count()} message(s)")
    finally:
        conn.close()
    return 0 if report.ran or not args.window else 1


if __name__ == "__main__":
    raise SystemExit(main())

"""``clef-ask``: score one synthetic message with the v2 questions and print the answers.

CLEF_BASE_URL=http://<your-llama-server>:8000 uv run --frozen clef-ask "some text"
"""

from __future__ import annotations

import argparse
import json
import sys
from collections.abc import Sequence
from dataclasses import asdict
from pathlib import Path

from .client import (
    ChoiceAnswer,
    ClefResponse,
    NoulAnswer,
    QuestionError,
    ResponseError,
    load_questions,
)
from .http import ClefClient, ClefConfigError, ClefHTTPError
from .retry import ClefSwapError, RetryPolicy
from .state import format_state

DEFAULT_QUESTIONS = Path(__file__).resolve().parents[2] / "questions" / "v2.json"
RETRY = RetryPolicy()
"""Retried when Clef is swapped out mid-call; see ``clef.retry``."""
DEFAULT_TOPIC = "local LLMs: running models with llama.cpp, model downloads, GPU setup and prompts"


def _short(label: str) -> str:
    """v2 levels read "high: threats of ..."; print only the name before the colon."""
    return label.split(":", 1)[0]


def render(response: ClefResponse) -> str:
    lines = []
    for qid, answer in response.answers.items():
        if isinstance(answer, NoulAnswer):
            detail = f"noul    p(yes)={answer.p_true:.3f}"
        elif isinstance(answer, ChoiceAnswer):
            share = answer.probabilities[answer.choice]
            detail = f"choice  {answer.choice} ({share:.0%})  confidence={answer.confidence:.2f}"
        else:
            top = answer.most_likely_level
            detail = (
                f"score   {answer.score:.2f} of {min(answer.legend)}-{max(answer.legend)}"
                f"  most likely: {_short(answer.legend[top])} ({answer.probabilities[top]:.0%})"
                f"  confidence={answer.confidence:.2f}"
            )
        lines.append(f"{qid:<9} {detail}")
    return "\n".join(lines)


def main(argv: Sequence[str] | None = None) -> int:
    parser = argparse.ArgumentParser(prog="clef-ask", description=__doc__)
    parser.add_argument("state", help="the (synthetic) message text to score")
    parser.add_argument("--questions", type=Path, default=DEFAULT_QUESTIONS)
    parser.add_argument("--channel-topic", default=DEFAULT_TOPIC, help="sent before the message")
    parser.add_argument("--json", action="store_true", help="print parsed answers as JSON")
    args = parser.parse_args(argv)
    try:
        client = ClefClient.from_env()
        state = format_state(args.state, args.channel_topic)
        response, _ = client.ask_retrying(state, load_questions(args.questions), RETRY)
    except (ClefConfigError, QuestionError) as err:
        print(f"clef-ask: {err}", file=sys.stderr)
        return 2
    except (ClefHTTPError, ClefSwapError, ResponseError, OSError) as err:
        print(f"clef-ask: {err}", file=sys.stderr)
        return 1
    print(json.dumps(asdict(response), indent=2) if args.json else render(response))
    return 0


if __name__ == "__main__":
    raise SystemExit(main())

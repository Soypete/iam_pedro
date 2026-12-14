"""``clef-disclosure``: the text to post in the server rules before the bot reads a channel.

    uv run --frozen clef-disclosure --config bot.json

Post it, then record the date for each channel in ``bot.json`` under
``disclosures``. The bot does not read a channel without one, and it skips
messages posted before that date.
"""

from __future__ import annotations

import argparse
import sys
from collections.abc import Sequence
from pathlib import Path
from string import Template

from ..bot.config import BotConfig, ConfigError, load_config

TEMPLATE = Path(__file__).resolve().parents[3] / "templates" / "disclosure.md"


def render_disclosure(config: BotConfig, template: Path = TEMPLATE) -> str:
    channels = ", ".join(f"<#{channel_id}>" for channel_id in config.watch_channels)
    return Template(template.read_text(encoding="utf-8")).substitute(
        channels=channels, retention_days=config.retention_days
    )


def main(argv: Sequence[str] | None = None) -> int:
    parser = argparse.ArgumentParser(prog="clef-disclosure", description=__doc__)
    parser.add_argument("--config", type=Path, required=True)
    args = parser.parse_args(argv)
    try:
        config = load_config(args.config)
    except (ConfigError, OSError) as err:
        print(f"clef-disclosure: {err}", file=sys.stderr)
        return 2
    print(render_disclosure(config), end="")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())

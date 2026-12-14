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

from ..actions.policy import ActionPolicy, ActionPolicyError, load_action_policy
from ..bot.config import BotConfig, ConfigError, load_config

ROOT = Path(__file__).resolve().parents[3]
TEMPLATE = ROOT / "templates" / "disclosure.md"
ACTIONS_TEMPLATE = ROOT / "templates" / "disclosure-actions.md"
"""Used when ``actions.enabled``: says the bot may warn and time out, and for how long."""


def longest_timeout_hours(policy: ActionPolicy) -> float:
    steps = [c.likely for c in policy.categories.values()]
    steps += [c.repeat.step for c in policy.categories.values() if c.repeat is not None]
    return max((s.duration_s for s in steps), default=0) / 3600


def render_disclosure(config: BotConfig, template: Path | None = None) -> str:
    channels = ", ".join(f"<#{channel_id}>" for channel_id in config.watch_channels)
    values: dict[str, object] = {"channels": channels, "retention_days": config.retention_days}
    if template is None:
        template = ACTIONS_TEMPLATE if config.actions.enabled else TEMPLATE
    if config.actions.enabled:
        policy = load_action_policy(ROOT / config.actions.policy)
        values["max_timeout_hours"] = f"{longest_timeout_hours(policy):g}"
    return Template(template.read_text(encoding="utf-8")).substitute(values)


def main(argv: Sequence[str] | None = None) -> int:
    parser = argparse.ArgumentParser(prog="clef-disclosure", description=__doc__)
    parser.add_argument("--config", type=Path, required=True)
    args = parser.parse_args(argv)
    try:
        config = load_config(args.config)
        text = render_disclosure(config)
    except (ConfigError, ActionPolicyError, OSError) as err:
        print(f"clef-disclosure: {err}", file=sys.stderr)
        return 2
    print(text, end="")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())

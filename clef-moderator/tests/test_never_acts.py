"""The bot never moderates by itself: no deletes, bans, kicks, timeouts or DMs.

A source scan is crude, but it fails loudly if someone adds such a call.
"""

import re
from pathlib import Path

from .helpers import ROOT

FORBIDDEN = re.compile(
    r"\.(delete|ban|unban|kick|timeout|edit_member|purge|create_dm|add_roles|remove_roles"
    r"|delete_messages|bulk_delete)\s*\("
)


def test_no_moderation_calls_anywhere_in_the_source() -> None:
    hits = []
    for path in sorted((ROOT / "src").rglob("*.py")):
        for number, line in enumerate(path.read_text(encoding="utf-8").splitlines(), start=1):
            if FORBIDDEN.search(line):
                hits.append(f"{path.relative_to(ROOT)}:{number}: {line.strip()}")
    assert hits == []


def test_the_scan_would_catch_one(tmp_path: Path) -> None:
    assert FORBIDDEN.search("await message.delete()")
    assert FORBIDDEN.search("await member.timeout(until)")
    assert FORBIDDEN.search("await guild.ban(user)")
    assert not FORBIDDEN.search('conn.execute("DELETE FROM jobs")')

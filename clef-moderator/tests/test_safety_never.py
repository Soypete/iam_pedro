"""Chapter 7: the never-automate list, enforced in code."""

import re

import discord
import pytest

from clef.bot.gateway import INVITE_PERMISSIONS
from clef.safety.never import FORBIDDEN_PERMISSIONS, NEVER_AUTOMATE, permission_violations

from .helpers import ROOT


def test_the_list_names_every_action_the_bot_must_never_take() -> None:
    names = {item.action for item in NEVER_AUTOMATE}
    for action in (
        "delete a message",
        "time out a member longer than 24 hours",
        "ban a member temporarily (ban + scheduled unban)",
        "kick a member",
        "ban a member",
        "change a member's roles",
        "DM a member",
        "post in a member channel, except a warning reply",
        "act on a possible self-harm message",
    ):
        assert action in names


def test_the_invite_permissions_hold_nothing_forbidden() -> None:
    assert permission_violations(INVITE_PERMISSIONS) == []


@pytest.mark.parametrize("name", sorted(FORBIDDEN_PERMISSIONS))
def test_each_forbidden_permission_is_caught(name: str) -> None:
    perms = discord.Permissions(**{name: True})
    assert name in permission_violations(perms)


def test_administrator_implies_everything_and_is_caught() -> None:
    assert "administrator" in permission_violations(discord.Permissions(administrator=True))


SEND = re.compile(r"\.send\s*\(")
MODERATION = re.compile(
    r"\.(delete|ban|unban|kick|timeout|edit_member|purge|create_dm|add_roles|remove_roles"
    r"|delete_messages|bulk_delete|reply|add_reaction|pin|unpin|create_invite|create_webhook"
    r"|edit_role|move_to|edit)\s*\("
)


def _lines() -> list[tuple[str, int, str]]:
    out = []
    for path in sorted((ROOT / "src").rglob("*.py")):
        for n, line in enumerate(path.read_text(encoding="utf-8").splitlines(), start=1):
            out.append((str(path.relative_to(ROOT / "src")), n, line))
    return out


def test_only_the_outbox_sends_anything() -> None:
    senders = {path for path, _, line in _lines() if SEND.search(line)}
    assert senders == {"clef/safety/outbox.py"}


def test_no_moderation_calls_anywhere() -> None:
    hits = [
        f"{p}:{n}: {line.strip()}"
        for p, n, line in _lines()
        if MODERATION.search(line)
        and not (p == "clef/safety/outbox.py" and line.strip() == "await message.edit(")
    ]
    assert hits == []


ROUTE = re.compile(r"\bDiscordRoute\s*\(|discord\.http\b")
WRITE_HTTP = re.compile(r"\b(http\.request|aiohttp|ClientSession|urlopen|HTTPConnection)\b")


def test_only_discord_rest_builds_discord_api_routes() -> None:
    users = {path for path, _, line in _lines() if ROUTE.search(line)}
    assert users == {"clef/actions/discord_rest.py"}


def test_discord_rest_makes_exactly_the_two_allowed_calls() -> None:
    source = (ROOT / "src" / "clef" / "actions" / "discord_rest.py").read_text(encoding="utf-8")
    routes = re.findall(r'DiscordRoute\(\s*"([A-Z]+)",\s*"([^"]+)"', source)
    assert sorted(routes) == [
        ("PATCH", "/guilds/{guild_id}/members/{user_id}"),
        ("POST", "/channels/{channel_id}/messages"),
    ]
    # The member PATCH sets only the timeout field: no nick, roles, mute or deaf.
    assert re.findall(
        r'"(communication_disabled_until|nick|roles|mute|deaf|channel_id)"', source
    ) == ["communication_disabled_until"]
    for forbidden in ("/bans", "/roles", "DELETE", "/pins", "/reactions", "/recipients"):
        assert forbidden not in source


def test_no_permanent_action_routes_anywhere() -> None:
    hits = [
        f"{p}:{n}: {line.strip()}"
        for p, n, line in _lines()
        if re.search(r"/bans|/prune|bulk-delete|\"DELETE\"", line)
    ]
    assert hits == []

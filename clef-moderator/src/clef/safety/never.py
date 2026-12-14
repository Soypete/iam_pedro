"""What the bot must never do, and the code that holds it to that.

The list is enforced in three places, not by a prompt or a promise:

1. Permissions: on start-up the bot checks its own permissions in the server and
   in each configured channel, and stops if it holds any in ``FORBIDDEN_PERMISSIONS``.
2. One outbox (``clef.safety.outbox``): the only code that sends anything. It posts
   only in the review channel and mentions only the owner.
3. A test scans the source: only the outbox sends messages, and no code calls a
   moderation API (delete, ban, kick, timeout, roles, DMs, reactions, pins).
"""

from __future__ import annotations

from dataclasses import dataclass

import discord


class NeverAutomateError(RuntimeError):
    """Something tried to do what the bot must never do. Nothing was sent."""


@dataclass(frozen=True)
class NeverItem:
    action: str
    enforced_by: str


NEVER_AUTOMATE: tuple[NeverItem, ...] = (
    NeverItem("delete a message", "no Manage Messages; source scan"),
    NeverItem("time out a member", "no Moderate Members; source scan"),
    NeverItem("kick a member", "no Kick Members; source scan"),
    NeverItem("ban a member", "no Ban Members; source scan"),
    NeverItem("change a member's roles", "no Manage Roles; source scan"),
    NeverItem("DM a member", "outbox posts only in the review channel; source scan"),
    NeverItem("post or reply in a member channel", "outbox posts only in the review channel"),
    NeverItem("react to or pin a message", "no Pin Messages; source scan"),
    NeverItem("mention anyone but the owner", "outbox allowed_mentions"),
    NeverItem("change server or channel settings", "no Manage Server or Manage Channels"),
)

FORBIDDEN_PERMISSIONS = frozenset(
    {
        "administrator",
        "manage_messages",
        "kick_members",
        "ban_members",
        "moderate_members",
        "manage_roles",
        "manage_guild",
        "manage_channels",
        "manage_webhooks",
        "manage_nicknames",
        "manage_threads",
        "manage_events",
        "manage_expressions",
        "pin_messages",
    }
)


def permission_violations(permissions: discord.Permissions) -> list[str]:
    """Names of forbidden permissions held, sorted."""
    return sorted(name for name in FORBIDDEN_PERMISSIONS if getattr(permissions, name))

"""What the bot must never do, and the code that holds it to that.

The list is enforced in three places, not by a prompt or a promise:

1. Permissions: on start-up the bot checks its own permissions in the server and
   in each configured channel, and stops if it holds any in ``FORBIDDEN_PERMISSIONS``
   or lacks one in ``REQUIRED_PERMISSIONS``.
2. One outbox (``clef.safety.outbox``) for the review channel, and one module
   (``clef.actions.discord_rest``) for the two governed actions: a capped timeout
   and a warning reply. Each action is authorized by Kei first (``clef.actions``).
3. A test scans the source: only those two modules send or change anything, and no
   code calls a permanent moderation API (delete, ban, kick, roles, DMs, pins).

Deployment change from the tutorial: the bot holds **Moderate Members** so it can
time members out (never longer than ``clef.actions.model.MAX_TIMEOUT_S``), and it
may reply to a flagged message with a warning. Everything else stays forbidden.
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
    NeverItem("time out a member longer than 24 hours", "MAX_TIMEOUT_S in code; Kei tool schema"),
    NeverItem("ban a member temporarily (ban + scheduled unban)", "no Ban Members; source scan"),
    NeverItem("kick a member", "no Kick Members; source scan"),
    NeverItem("ban a member", "no Ban Members; source scan"),
    NeverItem("change a member's roles", "no Manage Roles; source scan"),
    NeverItem("DM a member", "outbox posts only in the review channel; source scan"),
    NeverItem(
        "post in a member channel, except a warning reply",
        "only clef.actions.discord_rest replies, and only after Kei permits",
    ),
    NeverItem("act on a possible self-harm message", "planner and executor refuse; tests"),
    NeverItem("react to or pin a message", "no Pin Messages; source scan"),
    NeverItem(
        "mention anyone but the owner, or the author of a warned message",
        "outbox and discord_rest allowed_mentions",
    ),
    NeverItem("change server or channel settings", "no Manage Server or Manage Channels"),
)

FORBIDDEN_PERMISSIONS = frozenset(
    {
        "administrator",
        "manage_messages",
        "kick_members",
        "ban_members",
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


REQUIRED_PERMISSIONS = frozenset(
    {"view_channel", "read_message_history", "send_messages", "moderate_members"}
)
"""What the deployed bot needs; it refuses to start without them."""


def missing_permissions(permissions: discord.Permissions) -> list[str]:
    """Names of required permissions not held, sorted."""
    return sorted(name for name in REQUIRED_PERMISSIONS if not getattr(permissions, name))


def permission_violations(permissions: discord.Permissions) -> list[str]:
    """Names of forbidden permissions held, sorted."""
    return sorted(name for name in FORBIDDEN_PERMISSIONS if getattr(permissions, name))

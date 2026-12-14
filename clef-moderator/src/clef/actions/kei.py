"""Ask Kei, through the in-container kei-proxy, before every Discord action.

The bot acts as the Kei **service principal** ``clef-moderator`` (ADR-040/041):

1. ``POST /v1/tools:register`` once at start-up: the two Discord tools, as
   ``harness_executor`` write tools (``kei.tool-manifest/v3``, the shape
   haikeilabs-agentware's ``ToolSpec.to_wire`` produces);
2. ``PUT /v1/session`` with ``service_principal_name``: a session for the principal
   (bearer ``KEI_RUNTIME_TOKEN``);
3. ``POST /v1/authorize`` with ``X-Kei-Session`` before each action. Only
   ``permit``/``allow`` lets the action run; a deny, an error, a timeout or a
   malformed answer means no action (fail closed).

Kei's runtime is decision-only (ADR-039): the bot makes the Discord call itself.
The authorize response carries no decision id, so the action log keys on the
``span_id`` we send, which Kei's audit records too.

aiohttp (already installed with discord.py) talks to the Unix socket, so this
needs no extra dependency.
"""

from __future__ import annotations

import json
import logging
import uuid
from collections.abc import Mapping
from dataclasses import dataclass
from typing import Any, Protocol

import aiohttp

from .model import MAX_TIMEOUT_S, ActionKind, PlannedAction

log = logging.getLogger("clef.actions.kei")

SOCKET_ENV = "KEI_RUNTIME_SOCKET_PATH"
TOKEN_ENV = "KEI_RUNTIME_TOKEN"  # noqa: S105 - the variable name, not a token
PRINCIPAL_ENV = "CLEF_KEI_PRINCIPAL"
DEFAULT_SOCKET = "/run/kei-proxy/runtime.sock"
DEFAULT_PRINCIPAL = "clef-moderator"
EXECUTOR = "clef-moderator"
SESSION_SCHEMA = "kei.session/v2"
AUTHORIZE_REQUEST = "kei.authorize-request/v1"
AUTHORIZE_RESPONSE = "kei.authorize-response/v1"
MANIFEST_SCHEMA = "kei.tool-manifest/v3"
PERMIT = frozenset({"permit", "allow"})

TOOL_TIMEOUT = "discord.timeout_member"
TOOL_WARN = "discord.post_warning"

TOOL_FOR: dict[ActionKind, str] = {
    ActionKind.TIMEOUT: TOOL_TIMEOUT,
    ActionKind.CLEAR_TIMEOUT: TOOL_TIMEOUT,
    ActionKind.WARN: TOOL_WARN,
    ActionKind.RETRACT_WARNING: TOOL_WARN,
}


def tool_manifest() -> dict[str, Any]:
    """The two tools Kei can grant. Nothing else is registered, so nothing else can permit."""

    def tool(name: str, description: str, parameters: dict[str, Any]) -> dict[str, Any]:
        return {
            "name": name,
            "service": "discord",
            "source": "discord",
            "operation_class": "write",
            "route": {"harness_executor": {"executor": EXECUTOR, "registration": name}},
            "description": description,
            "parameters": parameters,
            "enabled": True,
        }

    return {
        "schema": MANIFEST_SCHEMA,
        "tools": [
            tool(
                TOOL_TIMEOUT,
                "Set or clear a temporary Discord member timeout. Never a ban or kick.",
                {
                    "type": "object",
                    "properties": {
                        "guild_id": {"type": "string"},
                        "user_id": {"type": "string"},
                        "duration_s": {"type": "integer", "minimum": 0, "maximum": MAX_TIMEOUT_S},
                    },
                    "required": ["guild_id", "user_id", "duration_s"],
                    "additionalProperties": False,
                },
            ),
            tool(
                TOOL_WARN,
                "Reply to one message with a short moderation notice, or withdraw one.",
                {
                    "type": "object",
                    "properties": {
                        "channel_id": {"type": "string"},
                        "message_id": {"type": "string"},
                        "kind": {"type": "string", "enum": ["warn", "retract_warning"]},
                    },
                    "required": ["channel_id", "message_id", "kind"],
                    "additionalProperties": False,
                },
            ),
        ],
    }


def resource_for(action: PlannedAction) -> str:
    if action.kind in (ActionKind.TIMEOUT, ActionKind.CLEAR_TIMEOUT):
        return f"guilds/{action.guild_id}/members/{action.user_id}"
    return f"channels/{action.channel_id}/messages"


def tool_args_for(action: PlannedAction) -> dict[str, Any]:
    if action.kind in (ActionKind.TIMEOUT, ActionKind.CLEAR_TIMEOUT):
        return {
            "guild_id": str(action.guild_id),
            "user_id": str(action.user_id),
            "duration_s": action.duration_s,
        }
    return {
        "channel_id": str(action.channel_id),
        "message_id": str(action.message_id),
        "kind": action.kind.value,
    }


@dataclass(frozen=True)
class AuthzResult:
    permitted: bool
    span_id: str
    reason: str
    """``reason_code`` from Kei, or our own code when Kei could not be asked."""
    session_id: str = ""
    policy_id: str = ""
    policy_bundle_version: str = ""


class Authorizer(Protocol):
    async def authorize(self, action: PlannedAction) -> AuthzResult: ...


class KeiError(RuntimeError):
    def __init__(self, code: str, detail: str = "") -> None:
        super().__init__(f"{code}: {detail}" if detail else code)
        self.code = code


class KeiProxyAuthorizer:
    """Service-principal session + authorize over the kei-proxy Unix socket."""

    def __init__(
        self,
        env: Mapping[str, str],
        *,
        timeout_s: float = 5.0,
        connector: aiohttp.BaseConnector | None = None,
    ) -> None:
        self._socket = env.get(SOCKET_ENV) or DEFAULT_SOCKET
        self._principal = env.get(PRINCIPAL_ENV) or DEFAULT_PRINCIPAL
        self._token = env.get(TOKEN_ENV, "")
        self._timeout = aiohttp.ClientTimeout(total=timeout_s)
        self._connector = connector
        self._session_id: str | None = None

    def __repr__(self) -> str:  # never show the token
        return f"KeiProxyAuthorizer(socket={self._socket!r}, principal={self._principal!r})"

    async def _request(
        self, method: str, path: str, body: Mapping[str, Any] | None, session_id: str = ""
    ) -> tuple[int, dict[str, Any]]:
        if not self._token:
            raise KeiError("missing_token", f"{TOKEN_ENV} is not set")
        headers = {"Authorization": f"Bearer {self._token}"}
        if session_id:
            headers["X-Kei-Session"] = session_id
        connector = self._connector or aiohttp.UnixConnector(path=self._socket)
        try:
            async with (
                aiohttp.ClientSession(
                    connector=connector,
                    connector_owner=self._connector is None,
                    timeout=self._timeout,
                    trust_env=False,
                ) as http,
                http.request(method, f"http://kei-proxy{path}", json=body, headers=headers) as resp,
            ):
                raw = await resp.text()
                try:
                    data = json.loads(raw) if raw else {}
                except ValueError:
                    raise KeiError("malformed_response", f"{path}: not JSON") from None
                if not isinstance(data, dict):
                    raise KeiError("malformed_response", f"{path}: not an object")
                return resp.status, data
        except (aiohttp.ClientError, TimeoutError, OSError) as err:
            raise KeiError("proxy_unreachable", type(err).__name__) from None

    async def register_tools(self) -> dict[str, Any]:
        status, body = await self._request("POST", "/v1/tools:register", tool_manifest())
        if status >= 300:
            raise KeiError("register_failed", f"HTTP {status} {body.get('code', '')}")
        return body

    async def open_session(self) -> str:
        status, body = await self._request(
            "PUT",
            "/v1/session",
            {"schema": SESSION_SCHEMA, "service_principal_name": self._principal},
        )
        session_id = body.get("session_id")
        if status >= 300 or not isinstance(session_id, str) or not session_id:
            raise KeiError("session_failed", f"HTTP {status} {body.get('code', '')}")
        if body.get("subject_type") not in (None, "service_principal"):
            raise KeiError("session_failed", "the session is not for a service principal")
        self._session_id = session_id
        return session_id

    async def authorize(self, action: PlannedAction) -> AuthzResult:
        span_id = str(uuid.uuid4())
        try:
            return await self._authorize(action, span_id, retry=True)
        except KeiError as err:
            log.error("kei authorize failed closed for flag %s: %s", action.flag_id, err.code)
            return AuthzResult(False, span_id, err.code, self._session_id or "")

    async def _authorize(self, action: PlannedAction, span_id: str, retry: bool) -> AuthzResult:
        session_id = self._session_id or await self.open_session()
        request = {
            "schema": AUTHORIZE_REQUEST,
            "tool": TOOL_FOR[action.kind],
            "action": action.kind.value,
            "resource": resource_for(action),
            "span_id": span_id,
            "framework": "clef-moderator",
            "tool_args": tool_args_for(action),
        }
        status, body = await self._request("POST", "/v1/authorize", request, session_id)
        reason = str(body.get("reason_code") or body.get("code") or "")
        if retry and reason == "session_not_found":
            self._session_id = None
            return await self._authorize(action, span_id, retry=False)
        if status >= 300 or body.get("schema") != AUTHORIZE_RESPONSE:
            raise KeiError("malformed_response", f"authorize HTTP {status} {reason}")
        decision = body.get("decision")
        return AuthzResult(
            permitted=isinstance(decision, str) and decision in PERMIT,
            span_id=span_id,
            reason=reason or str(decision),
            session_id=session_id,
            policy_id=str(body.get("policy_id") or ""),
            policy_bundle_version=str(body.get("policy_bundle_version") or ""),
        )

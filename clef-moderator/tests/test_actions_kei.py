"""The Kei client against a fake kei-proxy on a Unix socket (no network, no Kei)."""

from __future__ import annotations

import asyncio
import shutil
import tempfile
from collections.abc import Awaitable, Callable, Coroutine, Iterator
from dataclasses import dataclass, field
from pathlib import Path
from typing import Any

import pytest
from aiohttp import web

from clef.actions.kei import (
    TOOL_TIMEOUT,
    TOOL_WARN,
    KeiProxyAuthorizer,
    tool_manifest,
)
from clef.actions.model import MAX_TIMEOUT_S, ActionKind, PlannedAction

GUILD, CHANNEL, MEMBER = 111111111111111111, 222222222222222222, 555555555555555555
TIMEOUT = PlannedAction(ActionKind.TIMEOUT, "scam", 7, GUILD, CHANNEL, 9, MEMBER, 3600)
WARN = PlannedAction(ActionKind.WARN, "nsfw", 8, GUILD, CHANNEL, 9, MEMBER)


@dataclass
class FakeProxy:
    """Answers like kei-proxy: sessions, authorize, tools:register."""

    decision: str = "permit"
    lose_session_once: bool = False
    raw_authorize: str | None = None
    requests: list[tuple[str, str, dict[str, Any], dict[str, str]]] = field(default_factory=list)
    sessions: int = 0

    def app(self) -> web.Application:
        async def record(request: web.Request) -> dict[str, Any]:
            body = await request.json() if request.can_read_body else {}
            self.requests.append((request.method, request.path, body, dict(request.headers)))
            return body

        async def session(request: web.Request) -> web.Response:
            await record(request)
            self.sessions += 1
            return web.json_response(
                {
                    "schema": "kei.session/v2",
                    "session_id": f"ks_{self.sessions}",
                    "subject_type": "service_principal",
                    "service_principal_id": "sp_1",
                    "idle_ttl_seconds": 1800,
                },
                status=201,
            )

        async def authorize(request: web.Request) -> web.Response:
            await record(request)
            if self.raw_authorize is not None:
                return web.Response(text=self.raw_authorize)
            if self.lose_session_once:
                self.lose_session_once = False
                return web.json_response(
                    {
                        "schema": "kei.authorize-response/v1",
                        "decision": "deny",
                        "reason_code": "session_not_found",
                    }
                )
            return web.json_response(
                {
                    "schema": "kei.authorize-response/v1",
                    "decision": self.decision,
                    "reason_code": "permit" if self.decision == "permit" else "no_matching_permit",
                    "policy_id": "pol_1",
                    "policy_bundle_version": "12",
                }
            )

        async def register(request: web.Request) -> web.Response:
            await record(request)
            return web.json_response({"registered": 2})

        app = web.Application()
        app.router.add_put("/v1/session", session)
        app.router.add_post("/v1/authorize", authorize)
        app.router.add_post("/v1/tools:register", register)
        return app


@pytest.fixture
def sock_dir() -> Iterator[Path]:
    # AF_UNIX paths are limited to ~104 bytes on macOS; pytest's tmp_path is too long.
    path = Path(tempfile.mkdtemp(prefix="kei", dir="/tmp"))
    yield path
    shutil.rmtree(path, ignore_errors=True)


def with_proxy[T](
    proxy: FakeProxy,
    sock_dir: Path,
    body: Callable[[KeiProxyAuthorizer], Awaitable[T]],
    env: dict[str, str] | None = None,
) -> T:
    async def scenario() -> T:
        socket = sock_dir / "runtime.sock"
        runner = web.AppRunner(proxy.app())
        await runner.setup()
        await web.UnixSite(runner, str(socket)).start()
        try:
            values = {"KEI_RUNTIME_SOCKET_PATH": str(socket), "KEI_RUNTIME_TOKEN": "rt-test"}
            return await body(KeiProxyAuthorizer(values | (env or {})))
        finally:
            await runner.cleanup()

    return run(scenario())


def run[T](coro: Coroutine[Any, Any, T]) -> T:
    return asyncio.run(coro)


def test_the_manifest_registers_exactly_two_harness_write_tools() -> None:
    manifest = tool_manifest()
    assert manifest["schema"] == "kei.tool-manifest/v3"
    tools = {t["name"]: t for t in manifest["tools"]}
    assert set(tools) == {TOOL_TIMEOUT, TOOL_WARN}
    for tool in tools.values():
        assert tool["operation_class"] == "write"
        assert tool["route"] == {
            "harness_executor": {"executor": "clef-moderator", "registration": tool["name"]}
        }
        assert "required_capabilities" not in tool  # not allowed on a harness route
    duration = tools[TOOL_TIMEOUT]["parameters"]["properties"]["duration_s"]
    assert duration["maximum"] == MAX_TIMEOUT_S


def test_a_permit_opens_a_service_principal_session_and_sends_the_span(sock_dir: Path) -> None:
    proxy = FakeProxy()
    result = with_proxy(proxy, sock_dir, lambda kei: kei.authorize(TIMEOUT))
    assert result.permitted
    assert result.session_id == "ks_1"
    assert result.policy_id == "pol_1"
    (_, _, session_body, session_headers), (_, _, auth_body, auth_headers) = proxy.requests
    assert session_body == {"schema": "kei.session/v2", "service_principal_name": "clef-moderator"}
    assert session_headers["Authorization"] == "Bearer rt-test"
    assert auth_headers["X-Kei-Session"] == "ks_1"
    assert auth_body["tool"] == TOOL_TIMEOUT
    assert auth_body["resource"] == f"guilds/{GUILD}/members/{MEMBER}"
    assert auth_body["tool_args"] == {
        "guild_id": str(GUILD),
        "user_id": str(MEMBER),
        "duration_s": 3600,
    }
    assert auth_body["span_id"] == result.span_id


def test_a_warning_is_authorized_on_the_channel(sock_dir: Path) -> None:
    proxy = FakeProxy()
    with_proxy(proxy, sock_dir, lambda kei: kei.authorize(WARN))
    body = proxy.requests[-1][2]
    assert body["tool"] == TOOL_WARN
    assert body["resource"] == f"channels/{CHANNEL}/messages"


def test_a_deny_is_not_permitted(sock_dir: Path) -> None:
    result = with_proxy(FakeProxy(decision="deny"), sock_dir, lambda kei: kei.authorize(TIMEOUT))
    assert not result.permitted
    assert result.reason == "no_matching_permit"


def test_unmatched_is_not_permitted(sock_dir: Path) -> None:
    result = with_proxy(
        FakeProxy(decision="unmatched"), sock_dir, lambda kei: kei.authorize(TIMEOUT)
    )
    assert not result.permitted


def test_a_lost_session_is_reopened_once(sock_dir: Path) -> None:
    proxy = FakeProxy(lose_session_once=True)
    result = with_proxy(proxy, sock_dir, lambda kei: kei.authorize(TIMEOUT))
    assert result.permitted
    assert proxy.sessions == 2


def test_a_malformed_answer_fails_closed(sock_dir: Path) -> None:
    proxy = FakeProxy(raw_authorize="<html>oops</html>")
    result = with_proxy(proxy, sock_dir, lambda kei: kei.authorize(TIMEOUT))
    assert not result.permitted
    assert result.reason == "malformed_response"


def test_no_proxy_fails_closed(sock_dir: Path) -> None:
    kei = KeiProxyAuthorizer(
        {"KEI_RUNTIME_SOCKET_PATH": str(sock_dir / "absent.sock"), "KEI_RUNTIME_TOKEN": "x"}
    )
    result = run(kei.authorize(TIMEOUT))
    assert not result.permitted
    assert result.reason == "proxy_unreachable"


def test_no_token_fails_closed() -> None:
    result = run(KeiProxyAuthorizer({}).authorize(TIMEOUT))
    assert not result.permitted
    assert result.reason == "missing_token"


def test_the_token_never_shows_in_repr() -> None:
    assert "rt-secret" not in repr(KeiProxyAuthorizer({"KEI_RUNTIME_TOKEN": "rt-secret"}))


def test_tools_are_registered_through_the_socket(sock_dir: Path) -> None:
    proxy = FakeProxy()
    with_proxy(proxy, sock_dir, lambda kei: kei.register_tools())
    method, path, body, _ = proxy.requests[0]
    assert (method, path) == ("POST", "/v1/tools:register")
    assert body == tool_manifest()


def test_the_checked_in_manifest_matches_the_code() -> None:
    import json

    from .helpers import ROOT

    on_disk = json.loads((ROOT / "deploy" / "tools.json").read_text(encoding="utf-8"))
    assert on_disk == tool_manifest()

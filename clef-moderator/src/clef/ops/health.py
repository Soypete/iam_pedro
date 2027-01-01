"""``/healthz``, ``/livez`` and ``/metrics`` for Kubernetes, Prometheus and keep-alive.

Metrics carry ids and counts only, never message text. The text format is the
Prometheus exposition format, written by hand (no extra dependency).
"""

from __future__ import annotations

import sqlite3
from collections.abc import Callable
from dataclasses import dataclass
from datetime import UTC, datetime, timedelta

from aiohttp import web

STALE_ROUNDS = 3
"""How many loop intervals without a finished round before /healthz fails."""


@dataclass(frozen=True)
class BotState:
    gateway_connected: bool
    last_window_at: datetime | None
    score_errors_total: int
    last_round_at: datetime | None
    """When the background loop last finished a round (None: not yet)."""
    loop_alive: bool
    """Whether the background loop's task is still running."""


def _escape(value: str) -> str:
    return value.replace("\\", "\\\\").replace('"', '\\"').replace("\n", "\\n")


def render_metrics(state: BotState, conn: sqlite3.Connection) -> str:
    depth = int(conn.execute("SELECT count(*) FROM jobs").fetchone()[0])
    self_harm_open = int(
        conn.execute(
            "SELECT count(*) FROM flags WHERE route = 'owner_ping' AND decision IS NULL"
        ).fetchone()[0]
    )
    rows = conn.execute(
        "SELECT kind, category, outcome, count(*) FROM actions GROUP BY 1, 2, 3 ORDER BY 1, 2, 3"
    ).fetchall()
    last = state.last_window_at.timestamp() if state.last_window_at else 0.0
    lines = [
        "# HELP clef_gateway_connected 1 while the Discord gateway session is up.",
        "# TYPE clef_gateway_connected gauge",
        f"clef_gateway_connected {1 if state.gateway_connected else 0}",
        "# HELP clef_queue_depth Messages waiting to be scored.",
        "# TYPE clef_queue_depth gauge",
        f"clef_queue_depth {depth}",
        "# HELP clef_score_errors_total Messages Clef failed to score, since start.",
        "# TYPE clef_score_errors_total counter",
        f"clef_score_errors_total {state.score_errors_total}",
        "# HELP clef_self_harm_open Self-harm cards nobody has marked yet.",
        "# TYPE clef_self_harm_open gauge",
        f"clef_self_harm_open {self_harm_open}",
        "# HELP clef_last_score_window_timestamp Unix time of the last scoring window (0: none).",
        "# TYPE clef_last_score_window_timestamp gauge",
        f"clef_last_score_window_timestamp {last:.0f}",
        "# HELP clef_actions_total Actions tried, by kind, category and outcome (all time).",
        "# TYPE clef_actions_total counter",
    ]
    for kind, category, outcome, n in rows:
        labels = (
            f'action="{_escape(kind)}",category="{_escape(category)}",outcome="{_escape(outcome)}"'
        )
        lines.append(f"clef_actions_total{{{labels}}} {int(n)}")
    return "\n".join(lines) + "\n"


def build_app(
    state: Callable[[], BotState],
    conn: sqlite3.Connection,
    *,
    interval_s: float,
    clock: Callable[[], datetime] = lambda: datetime.now(UTC),
) -> web.Application:
    stale_after = timedelta(seconds=STALE_ROUNDS * interval_s)

    async def healthz(_: web.Request) -> web.Response:
        current = state()
        if not current.gateway_connected:
            return web.Response(status=503, text="gateway disconnected\n")
        if not current.loop_alive:
            return web.Response(status=503, text="background loop ended\n")
        if current.last_round_at is None or clock() - current.last_round_at > stale_after:
            return web.Response(status=503, text="no finished round recently\n")
        return web.Response(text="ok\n")

    async def livez(_: web.Request) -> web.Response:
        return web.Response(text="ok\n")

    async def metrics(_: web.Request) -> web.Response:
        return web.Response(
            text=render_metrics(state(), conn), content_type="text/plain", charset="utf-8"
        )

    app = web.Application()
    app.router.add_get("/healthz", healthz)
    app.router.add_get("/livez", livez)
    app.router.add_get("/metrics", metrics)
    return app


async def serve(app: web.Application, port: int) -> web.AppRunner:
    runner = web.AppRunner(app, access_log=None)
    await runner.setup()
    await web.TCPSite(runner, "0.0.0.0", port).start()  # noqa: S104 - the pod's port
    return runner

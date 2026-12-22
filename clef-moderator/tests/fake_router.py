"""A fake llama.cpp router on loopback that can swap Clef out mid-run.

Each POST /v1/systemone takes the next action from ``FakeRouter.script``:

- ``"timeout"``: answer too late (the client times out), as during a model reload;
- ``"not_running"``: HTTP 400 ``model name=clef is not running``, as after a swap;
- ``"bad_request"``: a real 400 (a broken question), which is NOT a swap;
- ``"ok"``: a normal answer (the default once the script runs out).

GET /v1/models answers in the real router shape. After a swap action it reports
another model ("qwen") loaded for ``qwen_polls_after_swap`` polls, then Clef.
Nothing here touches a real server.
"""

from __future__ import annotations

import json
import threading
import time
from collections.abc import Callable, Iterator
from contextlib import contextmanager
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from typing import Any, ClassVar

SWAPS = {"timeout", "not_running"}


def generic_answers(body: dict[str, Any]) -> dict[str, Any]:
    """A valid answer for every question asked (made-up numbers, not Clef output)."""
    answers: dict[str, Any] = {}
    for qid, q in body["questions"].items():
        if q["type"] == "noul":
            answers[qid] = {"type": "noul", "noul": 0.5}
        elif q["type"] == "choice":
            options = list(q["criteria"])
            share = 1 / len(options)
            answers[qid] = {
                "type": "choice",
                "choice": options[0],
                "probabilities": dict.fromkeys(options, share),
                "confidence": share,
            }
        else:
            levels = range(len(q["criteria"]))
            answers[qid] = {
                "type": "score",
                "score": 0.0,
                "legend": {str(n): q["criteria"][n] for n in levels},
                "probabilities": {str(n): (1.0 if n == 0 else 0.0) for n in levels},
                "confidence": 1.0,
            }
    return {"model": "clef", "answers": answers, "usage": {"input_tokens": 1, "output_tokens": 0}}


class FakeRouter(BaseHTTPRequestHandler):
    script: ClassVar[list[str]] = []
    answer: ClassVar[Callable[[dict[str, Any]], dict[str, Any]]] = staticmethod(generic_answers)
    late_by_s: ClassVar[float] = 0.6
    posts: ClassVar[list[tuple[str, str]]] = []
    """(action, state) for every POST, in order."""
    gets: ClassVar[int] = 0
    qwen_polls_after_swap: ClassVar[int] = 0
    qwen_polls_left: ClassVar[int] = 0
    lock: ClassVar[threading.Lock] = threading.Lock()

    def _reply(self, status: int, body: dict[str, Any]) -> None:
        raw = json.dumps(body).encode()
        try:
            self.send_response(status)
            self.send_header("Content-Type", "application/json")
            self.send_header("Content-Length", str(len(raw)))
            self.end_headers()
            self.wfile.write(raw)
        except (BrokenPipeError, ConnectionResetError):
            pass  # the client already gave up (a timeout)

    def do_POST(self) -> None:
        body = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
        with FakeRouter.lock:
            action = FakeRouter.script.pop(0) if FakeRouter.script else "ok"
            FakeRouter.posts.append((action, body["state"]))
            if action in SWAPS:
                FakeRouter.qwen_polls_left = FakeRouter.qwen_polls_after_swap
        if action == "timeout":
            time.sleep(FakeRouter.late_by_s)
            self._reply(200, FakeRouter.answer(body))
        elif action == "not_running":
            self._reply(400, {"error": {"code": 400, "message": "model name=clef is not running"}})
        elif action == "bad_request":
            self._reply(400, {"error": 'questions.topic: "instructions" must be provided'})
        else:
            self._reply(200, FakeRouter.answer(body))

    def do_GET(self) -> None:
        with FakeRouter.lock:
            FakeRouter.gets += 1
            qwen = FakeRouter.qwen_polls_left > 0
            FakeRouter.qwen_polls_left = max(FakeRouter.qwen_polls_left - 1, 0)
        status = {
            "clef": "unloaded" if qwen else "loaded",
            "qwen": "loaded" if qwen else "unloaded",
        }
        self._reply(200, {"data": [{"id": k, "status": {"value": v}} for k, v in status.items()]})

    def log_message(self, format: str, *args: Any) -> None:
        pass


@contextmanager
def fake_router(
    script: list[str] | None = None,
    *,
    answer: Callable[[dict[str, Any]], dict[str, Any]] = generic_answers,
    qwen_polls_after_swap: int = 0,
) -> Iterator[str]:
    FakeRouter.script = list(script or [])
    FakeRouter.answer = staticmethod(answer)
    FakeRouter.posts = []
    FakeRouter.gets = 0
    FakeRouter.qwen_polls_after_swap = qwen_polls_after_swap
    FakeRouter.qwen_polls_left = 0
    server = ThreadingHTTPServer(("127.0.0.1", 0), FakeRouter)
    threading.Thread(target=server.serve_forever, daemon=True).start()
    try:
        yield f"http://127.0.0.1:{server.server_address[1]}"
    finally:
        server.shutdown()
        server.server_close()

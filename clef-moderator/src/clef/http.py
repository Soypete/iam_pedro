"""Send a request to Clef over HTTP, with the standard library only.

The base URL comes from ``CLEF_BASE_URL`` (for example ``http://<your-llama-server>:8000``).
There is no default host in code: if it is unset, the client refuses to start.
"""

from __future__ import annotations

import json
import os
import urllib.error
import urllib.parse
import urllib.request
from collections.abc import Callable, Mapping

from .client import (
    ClefResponse,
    NoulQuestion,
    Question,
    ResponseError,
    build_request,
    parse_response,
)
from .retry import RetryPolicy, call_with_retry, warm_up

ENV_VAR = "CLEF_BASE_URL"
PATH = "/v1/systemone"
MODELS_PATH = "/v1/models"
DEFAULT_RETRY = RetryPolicy()
WARM_UP_STATE = "warm-up check"
WARM_UP_QUESTIONS: Mapping[str, Question] = {
    "ready": NoulQuestion(instructions="Is this a short readiness check?")
}


class ClefConfigError(ValueError):
    """The base URL is missing or not one we accept."""


class ClefHTTPError(RuntimeError):
    """Clef answered with a non-2xx status."""

    def __init__(self, status: int, detail: str) -> None:
        super().__init__(f"Clef returned HTTP {status}: {detail}")
        self.status = status
        self.detail = detail


def _check_base_url(url: str) -> str:
    parts = urllib.parse.urlsplit(url.strip())
    if parts.scheme not in {"http", "https"} or not parts.hostname:
        raise ClefConfigError(f"{ENV_VAR} must look like http://host:port, got {url!r}")
    if parts.username or parts.password:
        raise ClefConfigError(f"{ENV_VAR} must not hold credentials")
    if parts.path not in {"", "/"} or parts.query or parts.fragment:
        raise ClefConfigError(f"{ENV_VAR} is the server root only, without a path or query")
    return f"{parts.scheme}://{parts.netloc}"


class ClefClient:
    MAX_RESPONSE_BYTES = 1 << 20  # 1 MiB; a 3-question answer is under 1 KiB.

    def __init__(self, base_url: str, timeout: float = 180.0) -> None:
        # The timeout is long because a cold call loads Clef first (about 86 s on
        # the reference server). A warm call takes well under a second.
        self.base_url = _check_base_url(base_url)
        self.timeout = timeout
        # An empty ProxyHandler: never send message text through an HTTP_PROXY
        # setting from the environment.
        self._opener = urllib.request.build_opener(urllib.request.ProxyHandler({}))

    @classmethod
    def from_env(cls, timeout: float = 180.0) -> ClefClient:
        url = os.environ.get(ENV_VAR, "").strip()
        if not url:
            raise ClefConfigError(f"set {ENV_VAR}, for example http://<your-llama-server>:8000")
        return cls(url, timeout=timeout)

    def _read_json(self, request: urllib.request.Request, timeout: float) -> object:
        try:
            with self._opener.open(request, timeout=timeout) as reply:
                raw = reply.read(self.MAX_RESPONSE_BYTES + 1)
        except urllib.error.HTTPError as err:
            detail = err.read(4096).decode("utf-8", "replace").strip()
            raise ClefHTTPError(err.code, detail) from None
        if len(raw) > self.MAX_RESPONSE_BYTES:
            raise ResponseError("response is too large")
        try:
            return json.loads(raw)
        except ValueError:
            raise ResponseError("response is not JSON") from None

    def list_models(self) -> object:
        """``GET /v1/models``: read-only, so the scorer can see what is loaded."""
        request = urllib.request.Request(  # noqa: S310 - scheme checked in _check_base_url
            self.base_url + MODELS_PATH, method="GET", headers={"Accept": "application/json"}
        )
        return self._read_json(request, timeout=min(self.timeout, 15.0))

    def ask(
        self, state: str, questions: Mapping[str, Question], *, timeout: float | None = None
    ) -> ClefResponse:
        body = json.dumps(build_request(state, questions)).encode("utf-8")
        request = urllib.request.Request(  # noqa: S310 - scheme checked in _check_base_url
            self.base_url + PATH,
            data=body,
            method="POST",
            headers={"Content-Type": "application/json", "Accept": "application/json"},
        )
        wait = self.timeout if timeout is None else min(timeout, self.timeout)
        decoded = self._read_json(request, timeout=wait)
        return parse_response(decoded, expected=set(questions))

    def ask_retrying(
        self,
        state: str,
        questions: Mapping[str, Question],
        policy: RetryPolicy = DEFAULT_RETRY,
        *,
        ready: Callable[[], bool] | None = None,
    ) -> tuple[ClefResponse, int]:
        """``ask``, retried when Clef is swapped out (see ``clef.retry``).

        Returns the answer and how many tries it took.
        """
        return call_with_retry(lambda: self.ask(state, questions), policy, ready=ready)

    def warm_up(self, deadline_s: float = 180.0, poll_s: float = 5.0) -> float:
        """Send one small request until Clef answers; the first call loads it (about 86 s)."""
        return warm_up(
            lambda remaining: self.ask(WARM_UP_STATE, WARM_UP_QUESTIONS, timeout=remaining),
            deadline_s=deadline_s,
            poll_s=poll_s,
        )

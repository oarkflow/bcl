"""Small dependency-free client for the BCL DecisionService HTTP API."""

from __future__ import annotations

import json
from typing import Any, Mapping, Sequence
from urllib.error import HTTPError, URLError
from urllib.parse import quote
from urllib.request import Request, urlopen


class BCLAPIError(RuntimeError):
    def __init__(self, status: int, code: str, message: str) -> None:
        super().__init__(message)
        self.status = status
        self.code = code


class BCLClient:
    def __init__(self, base_url: str, *, token: str | None = None, timeout: float = 10.0) -> None:
        self.base_url = base_url.rstrip("/")
        self.token = token
        self.timeout = timeout

    def decisions(self) -> list[str]:
        return self._request("GET", "/v1/decisions")['decisions']

    def evaluate(self, decision: str, input: Mapping[str, Any], **options: Any) -> dict[str, Any]:
        return self._request("POST", f"/v1/decisions/{quote(decision, safe='')}/evaluate", {"input": input, **options})

    def explain(self, decision: str, input: Mapping[str, Any], **options: Any) -> dict[str, Any]:
        return self._request("POST", f"/v1/decisions/{quote(decision, safe='')}/explain", {"input": input, **options})

    def batch(self, decision: str, *, cases: Sequence[Mapping[str, Any]] | None = None, dataset: str | None = None) -> dict[str, Any]:
        body: dict[str, Any] = {}
        if cases is not None:
            body["cases"] = list(cases)
        if dataset is not None:
            body["dataset"] = dataset
        return self._request("POST", f"/v1/decisions/{quote(decision, safe='')}/batch", body)

    def _request(self, method: str, path: str, body: Mapping[str, Any] | None = None) -> Any:
        headers = {"Accept": "application/json"}
        if body is not None:
            headers["Content-Type"] = "application/json"
        if self.token:
            headers["Authorization"] = f"Bearer {self.token}"
        data = None if body is None else json.dumps(body, separators=(",", ":")).encode()
        request = Request(self.base_url + path, data=data, headers=headers, method=method)
        try:
            with urlopen(request, timeout=self.timeout) as response:
                envelope = json.loads(response.read())
        except HTTPError as exc:
            try:
                envelope = json.loads(exc.read())
            except (ValueError, OSError):
                raise BCLAPIError(exc.code, "http_error", str(exc)) from exc
            error = envelope.get("error") or {}
            raise BCLAPIError(exc.code, error.get("code", "http_error"), error.get("message", str(exc))) from exc
        except (URLError, TimeoutError) as exc:
            raise BCLAPIError(0, "connection_error", str(exc)) from exc
        if envelope.get("api_version") != 1:
            raise BCLAPIError(0, "protocol_error", "unsupported BCL API envelope")
        return envelope.get("result")

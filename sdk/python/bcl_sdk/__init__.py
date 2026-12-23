"""Typed client for the BCL decision service (``bcl serve`` /
``DecisionService.Handler()`` in Go).

Standard library only (``urllib``). Every endpoint answers with a versioned
envelope ``{"api_version": 1, "result": ...}`` or
``{"api_version": 1, "error": {"code", "message"}}``; this client unwraps it
and raises :class:`BCLServiceError` on failure.

Example::

    from bcl_sdk import BCLClient

    client = BCLClient("http://127.0.0.1:8080")
    result = client.evaluate("credit_access", {"applicant": {"age": 32, "score": 780}})
    print(result["effect"], result["allowed"])
"""

from __future__ import annotations

import json
import urllib.error
import urllib.parse
import urllib.request
from dataclasses import dataclass, field
from typing import Any, Callable, Dict, List, Mapping, Optional, Sequence, TypedDict

__all__ = [
    "BCLClient",
    "BCLServiceError",
    "DecisionResult",
    "BatchReport",
    "GateReport",
    "__version__",
]

__version__ = "2.0.0"

JsonObject = Dict[str, Any]


class DecisionResult(TypedDict, total=False):
    """Mirrors the Go ``DecisionResult`` JSON shape."""

    program_hash: str
    program_version: str
    decision_id: str
    effect: str
    allowed: bool
    policy_id: str
    reason: str
    reason_code: str
    tags: List[str]
    score: float
    outcome: JsonObject
    attributes: JsonObject
    metadata: JsonObject
    actions: List[JsonObject]
    events: List[JsonObject]
    obligations: List[JsonObject]
    advice: List[JsonObject]
    rank: JsonObject
    ranks: List[JsonObject]
    counterfactuals: List[JsonObject]
    evaluated: int
    trace: List[str]
    explain: List[Any]
    explain_graph: List[Any]
    diagnostics: List[JsonObject]


class BatchReport(TypedDict, total=False):
    decision_id: str
    cases: List[JsonObject]
    effect_counts: Dict[str, int]
    failed_count: int
    default_only_count: int
    diagnostics: List[JsonObject]


class GateReport(TypedDict, total=False):
    bundle_id: str
    passed: bool
    results: List[JsonObject]
    diagnostics: List[JsonObject]


class BCLServiceError(Exception):
    """The service answered with an error envelope (or unusable body)."""

    def __init__(self, status: int, code: str, message: str) -> None:
        super().__init__(message)
        self.status = status
        self.code = code
        self.message = message

    def __repr__(self) -> str:  # pragma: no cover - cosmetic
        return f"BCLServiceError(status={self.status}, code={self.code!r}, message={self.message!r})"


# A transport takes (method, url, headers, body_bytes|None, timeout) and
# returns (status, body_bytes). Injectable for tests and custom stacks.
Transport = Callable[[str, str, Mapping[str, str], Optional[bytes], float], "tuple[int, bytes]"]


def _urllib_transport(
    method: str,
    url: str,
    headers: Mapping[str, str],
    body: Optional[bytes],
    timeout: float,
) -> "tuple[int, bytes]":
    request = urllib.request.Request(url, data=body, method=method, headers=dict(headers))
    try:
        with urllib.request.urlopen(request, timeout=timeout) as response:
            return response.status, response.read()
    except urllib.error.HTTPError as err:
        # Error envelopes are JSON bodies, not transport failures.
        return err.code, err.read()


@dataclass
class BCLClient:
    """Client for one BCL decision service base URL."""

    base_url: str
    headers: Mapping[str, str] = field(default_factory=dict)
    timeout: float = 30.0
    transport: Transport = _urllib_transport

    def __post_init__(self) -> None:
        self.base_url = self.base_url.rstrip("/")

    # -- service ---------------------------------------------------------

    def health(self) -> JsonObject:
        """GET /healthz — liveness."""
        return self._request("GET", "/healthz")

    def ready(self) -> JsonObject:
        """GET /readyz — raises BCLServiceError(not_ready) until loaded."""
        return self._request("GET", "/readyz")

    def list_decisions(self) -> List[str]:
        """GET /v1/decisions — sorted decision IDs."""
        return list(self._request("GET", "/v1/decisions")["decisions"])

    # -- decisions -------------------------------------------------------

    def evaluate(
        self,
        decision_id: str,
        input: JsonObject,
        *,
        include_explain: bool = False,
        counterfactuals: bool = False,
        strict: bool = False,
    ) -> DecisionResult:
        """POST /v1/decisions/{id}/evaluate"""
        return self._request(
            "POST",
            f"/v1/decisions/{urllib.parse.quote(decision_id, safe='')}/evaluate",
            {
                "input": input,
                "include_explain": include_explain or None,
                "counterfactuals": counterfactuals or None,
                "strict": strict or None,
            },
        )

    def evaluate_with_extras(
        self,
        decision_id: str,
        input: JsonObject,
        *,
        include_gates: bool = True,
        include_features: bool = False,
        include_explain: bool = False,
        counterfactuals: bool = False,
        strict: bool = False,
        bundle: Optional[str] = None,
    ) -> JsonObject:
        """Evaluate with gates and/or platform features: {decision, gates}."""
        return self._request(
            "POST",
            f"/v1/decisions/{urllib.parse.quote(decision_id, safe='')}/evaluate",
            {
                "input": input,
                "include_gates": include_gates or None,
                "include_features": include_features or None,
                "include_explain": include_explain or None,
                "counterfactuals": counterfactuals or None,
                "strict": strict or None,
                "bundle": bundle,
            },
        )

    def explain(
        self,
        decision_id: str,
        input: JsonObject,
        *,
        counterfactuals: bool = False,
        strict: bool = False,
    ) -> DecisionResult:
        """POST /v1/decisions/{id}/explain — evaluate with the trace on."""
        return self._request(
            "POST",
            f"/v1/decisions/{urllib.parse.quote(decision_id, safe='')}/explain",
            {
                "input": input,
                "counterfactuals": counterfactuals or None,
                "strict": strict or None,
            },
        )

    def batch(self, decision_id: str, cases: Sequence[JsonObject]) -> BatchReport:
        """POST /v1/decisions/{id}/batch with inline cases."""
        return self._request(
            "POST",
            f"/v1/decisions/{urllib.parse.quote(decision_id, safe='')}/batch",
            {"cases": list(cases)},
        )

    def batch_dataset(self, decision_id: str, dataset: str) -> BatchReport:
        """POST /v1/decisions/{id}/batch against a declared dataset."""
        return self._request(
            "POST",
            f"/v1/decisions/{urllib.parse.quote(decision_id, safe='')}/batch",
            {"dataset": dataset},
        )

    def gates(
        self,
        decision_id: str,
        input: JsonObject,
        *,
        bundle: Optional[str] = None,
    ) -> GateReport:
        """Gate report for the decision's bundle (via evaluate+gates)."""
        extras = self.evaluate_with_extras(
            decision_id, input, include_gates=True, bundle=bundle
        )
        gates = extras.get("gates")
        if gates is None:
            raise BCLServiceError(200, "missing_gates", "service response did not include a gate report")
        return gates

    # -- plumbing --------------------------------------------------------

    def _request(self, method: str, path: str, body: Optional[JsonObject] = None) -> Any:
        headers = dict(self.headers)
        headers["Accept"] = "application/json"
        payload: Optional[bytes] = None
        if body is not None:
            # Drop None values so optional flags stay absent, not null.
            clean = {k: v for k, v in body.items() if v is not None}
            payload = json.dumps(clean).encode("utf-8")
            headers["Content-Type"] = "application/json"
        status, data = self.transport(method, self.base_url + path, headers, payload, self.timeout)
        try:
            envelope = json.loads(data.decode("utf-8"))
        except (ValueError, UnicodeDecodeError):
            raise BCLServiceError(status, "invalid_response", f"service returned non-JSON (HTTP {status})")
        if not isinstance(envelope, dict):
            raise BCLServiceError(status, "invalid_response", "service returned a non-object envelope")
        error = envelope.get("error")
        if status < 200 or status >= 300 or error:
            if isinstance(error, dict):
                raise BCLServiceError(status, str(error.get("code", "http_error")), str(error.get("message", f"HTTP {status}")))
            raise BCLServiceError(status, "http_error", f"HTTP {status}")
        return envelope.get("result")

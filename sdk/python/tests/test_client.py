"""Tests for bcl_sdk against a real loopback HTTP server speaking the
decision-service envelope, plus pure request-building checks."""

import json
import threading
import unittest
from http.server import BaseHTTPRequestHandler, HTTPServer

from bcl_sdk import BCLClient, BCLServiceError


class FakeService(BaseHTTPRequestHandler):
    requests = []

    def log_message(self, *args):  # silence
        pass

    def _send(self, status, payload):
        body = json.dumps(payload).encode()
        self.send_response(status)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def do_GET(self):
        FakeService.requests.append(("GET", self.path, None))
        if self.path == "/healthz":
            self._send(200, {"api_version": 1, "result": {"status": "ok"}})
        elif self.path == "/v1/decisions":
            self._send(200, {"api_version": 1, "result": {"decisions": ["credit_access"]}})
        else:
            self._send(404, {"api_version": 1, "error": {"code": "not_found", "message": "nope"}})

    def do_POST(self):
        length = int(self.headers.get("Content-Length", 0))
        body = json.loads(self.rfile.read(length) or b"{}")
        FakeService.requests.append(("POST", self.path, body))
        if self.path == "/v1/decisions/credit_access/evaluate":
            score = body["input"]["applicant"]["score"]
            result = {
                "decision_id": "credit_access",
                "effect": "allow" if score >= 700 else "deny",
                "allowed": score >= 700,
                "evaluated": 2,
            }
            if body.get("include_gates"):
                self._send(200, {"api_version": 1, "result": {
                    "decision": result,
                    "gates": {"bundle_id": "credit", "passed": True, "results": []},
                }})
            else:
                self._send(200, {"api_version": 1, "result": result})
        elif self.path == "/v1/decisions/credit_access/batch":
            cases = body.get("cases", [])
            self._send(200, {"api_version": 1, "result": {
                "decision_id": "credit_access",
                "failed_count": 0,
                "effect_counts": {"allow": len(cases)},
            }})
        elif self.path.startswith("/v1/decisions/"):
            self._send(404, {"api_version": 1, "error": {
                "code": "unknown_decision", "message": 'unknown decision "nope"'}})
        else:
            self._send(404, {"api_version": 1, "error": {"code": "not_found", "message": "nope"}})


class ClientTest(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.server = HTTPServer(("127.0.0.1", 0), FakeService)
        cls.thread = threading.Thread(target=cls.server.serve_forever, daemon=True)
        cls.thread.start()
        cls.base = f"http://127.0.0.1:{cls.server.server_address[1]}"

    @classmethod
    def tearDownClass(cls):
        cls.server.shutdown()

    def setUp(self):
        FakeService.requests = []
        self.client = BCLClient(self.base)

    def test_health_and_list(self):
        self.assertEqual(self.client.health(), {"status": "ok"})
        self.assertEqual(self.client.list_decisions(), ["credit_access"])

    def test_evaluate_unwraps_envelope(self):
        result = self.client.evaluate(
            "credit_access", {"applicant": {"age": 32, "score": 780}})
        self.assertEqual(result["effect"], "allow")
        self.assertTrue(result["allowed"])
        # Optional flags are absent, not null.
        _, _, body = FakeService.requests[-1]
        self.assertNotIn("strict", body)
        self.assertNotIn("counterfactuals", body)

    def test_evaluate_deny_and_gates(self):
        result = self.client.evaluate(
            "credit_access", {"applicant": {"age": 32, "score": 650}})
        self.assertEqual(result["effect"], "deny")
        gates = self.client.gates(
            "credit_access", {"applicant": {"age": 32, "score": 780}})
        self.assertTrue(gates["passed"])

    def test_batch(self):
        report = self.client.batch("credit_access", [
            {"id": "prime", "input": {"applicant": {"score": 780}},
             "expect": {"effect": "allow"}},
        ])
        self.assertEqual(report["failed_count"], 0)
        _, path, body = FakeService.requests[-1]
        self.assertTrue(path.endswith("/batch"))
        self.assertEqual(len(body["cases"]), 1)

    def test_error_envelope_raises(self):
        with self.assertRaises(BCLServiceError) as ctx:
            self.client.evaluate("nope", {})
        self.assertEqual(ctx.exception.status, 404)
        self.assertEqual(ctx.exception.code, "unknown_decision")

    def test_decision_id_is_url_escaped(self):
        seen = {}

        def transport(method, url, headers, body, timeout):
            seen["url"] = url
            return 200, json.dumps(
                {"api_version": 1, "result": {"effect": "allow", "allowed": True,
                                             "evaluated": 1}}).encode()

        client = BCLClient("http://example.test/", transport=transport)
        client.evaluate("a/b c", {})
        self.assertEqual(
            seen["url"], "http://example.test/v1/decisions/a%2Fb%20c/evaluate")


if __name__ == "__main__":
    unittest.main()

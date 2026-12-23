# bcl-sdk — Python SDK

Client for the BCL decision service (`bcl serve`, or
`DecisionService.Handler()` in Go). **Standard library only** — no
dependencies to install.

```python
from bcl_sdk import BCLClient, BCLServiceError

client = BCLClient("http://127.0.0.1:8080",
                   headers={"Authorization": "Bearer ..."})

result = client.evaluate("credit_access",
                         {"applicant": {"age": 32, "score": 780}})
print(result["effect"], result["allowed"], result.get("reason_code"))

explained = client.explain("credit_access",
                           {"applicant": {"age": 32, "score": 650}})
print(explained.get("trace"))

report = client.batch("credit_access", [
    {"id": "prime", "input": {"applicant": {"age": 32, "score": 780}},
     "expect": {"effect": "allow"}},
    {"id": "weak", "input": {"applicant": {"age": 32, "score": 650}},
     "expect": {"effect": "deny"}},
])
print(report.get("failed_count", 0), report.get("effect_counts"))

gates = client.gates("credit_access",
                     {"applicant": {"age": 32, "score": 780}})
print("gates passed:", gates["passed"])

try:
    client.evaluate("nope", {})
except BCLServiceError as err:
    print(err.status, err.code, err.message)  # 404 unknown_decision ...
```

Methods: `health`, `ready`, `list_decisions`, `evaluate`,
`evaluate_with_extras` (gates/features), `explain`, `batch`,
`batch_dataset`, `gates`. The versioned response envelope is unwrapped;
`DecisionResult`/`BatchReport`/`GateReport` TypedDicts mirror the Go JSON
shapes.

Install from this directory with `pip install .`, or just put it on
`PYTHONPATH`. Tests: `python3 -m unittest discover -s tests -v`.

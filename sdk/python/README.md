# BCL Python client

`bcl_client.py` is a dependency-free synchronous client for `bcl serve`.

```python
from bcl_client import BCLClient

client = BCLClient("http://127.0.0.1:8080")
result = client.evaluate("eligibility", {"applicant": {"age": 25}})
print(result["effect"])
```

The client exposes `decisions()`, `evaluate()`, `explain()`, and `batch()`. It
raises `BCLAPIError` with `status`, `code`, and a readable message for service
and connection errors. Inputs are sent only in the request body; the SDK does
not log or persist them.

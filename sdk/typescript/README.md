# BCL TypeScript client

`src/index.ts` provides a small fetch based client for `bcl serve`.

```ts
import { BCLClient } from "./src/index.js";

const bcl = new BCLClient("http://127.0.0.1:8080");
const result = await bcl.evaluate("eligibility", { applicant: { age: 25 } });
console.log(result.effect);
```

The client exposes `decisions()`, `evaluate()`, `explain()`, and `batch()`. Pass
`{ token }` when the service is protected by bearer-token middleware. API errors
are reported as `BCLAPIError` with status and stable error code.

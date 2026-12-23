/**
 * Typed client for the BCL decision service (`bcl serve` /
 * DecisionService.Handler). Zero runtime dependencies: uses the global
 * `fetch` available in Node 18+, Deno, Bun and browsers.
 *
 * Every endpoint answers with a versioned envelope
 * `{ api_version: 1, result }` or `{ api_version: 1, error: {code, message} }`;
 * this client unwraps it and throws {@link BCLServiceError} on failure.
 */

export type JsonObject = Record<string, unknown>;

export interface Diagnostic {
  severity: string;
  code?: string;
  message: string;
  span?: unknown;
  [key: string]: unknown;
}

export interface DecisionAction {
  id?: string;
  type?: string;
  [key: string]: unknown;
}

export interface DecisionRank {
  id?: string;
  score?: number;
  [key: string]: unknown;
}

export interface DecisionCounterfactual {
  path?: string;
  current?: unknown;
  target?: unknown;
  reason?: string;
  rule_id?: string;
  [key: string]: unknown;
}

/** Mirrors the Go `DecisionResult` JSON shape. */
export interface DecisionResult {
  program_hash?: string;
  program_version?: string;
  decision_id?: string;
  effect: string;
  allowed: boolean;
  policy_id?: string;
  reason?: string;
  reason_code?: string;
  tags?: string[];
  score?: number;
  outcome?: JsonObject;
  attributes?: JsonObject;
  metadata?: JsonObject;
  actions?: DecisionAction[];
  events?: DecisionAction[];
  obligations?: DecisionAction[];
  advice?: DecisionAction[];
  rank?: DecisionRank;
  ranks?: DecisionRank[];
  counterfactuals?: DecisionCounterfactual[];
  evaluated: number;
  trace?: string[];
  explain?: unknown[];
  explain_graph?: unknown[];
  diagnostics?: Diagnostic[];
}

export interface EvaluateOptions {
  includeExplain?: boolean;
  includeGates?: boolean;
  includeFeatures?: boolean;
  counterfactuals?: boolean;
  strict?: boolean;
  bundle?: string;
  signal?: AbortSignal;
}

/** Returned instead of a bare result when gates/features are requested. */
export interface EvaluateWithExtras {
  decision: DecisionResult;
  gates?: GateReport;
  features?: unknown;
}

export interface BatchCase {
  id?: string;
  input?: JsonObject;
  expect?: JsonObject;
}

export interface BatchCaseResult {
  id?: string;
  result?: DecisionResult;
  passed: boolean;
  default_only?: boolean;
  diagnostics?: Diagnostic[];
}

export interface BatchReport {
  decision_id: string;
  cases?: BatchCaseResult[];
  effect_counts?: Record<string, number>;
  rule_hit_counts?: Record<string, number>;
  matched_rule_counts?: Record<string, number>;
  selected_rule_counts?: Record<string, number>;
  hit_rules?: string[];
  unhit_rules?: string[];
  default_only_cases?: string[];
  default_only_count?: number;
  failed_count?: number;
  diagnostics?: Diagnostic[];
}

export interface GateResult {
  id: string;
  passed: boolean;
  diagnostics?: Diagnostic[];
  batch?: BatchReport;
}

export interface GateReport {
  bundle_id?: string;
  passed: boolean;
  results?: GateResult[];
  diagnostics?: Diagnostic[];
}

export class BCLServiceError extends Error {
  readonly status: number;
  readonly code: string;

  constructor(status: number, code: string, message: string) {
    super(message);
    this.name = "BCLServiceError";
    this.status = status;
    this.code = code;
  }
}

export interface BCLClientOptions {
  /** Extra headers sent on every request (e.g. Authorization). */
  headers?: Record<string, string>;
  /** Custom fetch implementation; defaults to the global fetch. */
  fetch?: typeof fetch;
}

export class BCLClient {
  private readonly baseUrl: string;
  private readonly headers: Record<string, string>;
  private readonly fetchFn: typeof fetch;

  constructor(baseUrl: string, options: BCLClientOptions = {}) {
    this.baseUrl = baseUrl.replace(/\/+$/, "");
    this.headers = options.headers ?? {};
    const fetchFn = options.fetch ?? globalThis.fetch;
    if (typeof fetchFn !== "function") {
      throw new Error("BCLClient needs a fetch implementation (Node 18+, Deno, Bun, or a browser)");
    }
    this.fetchFn = fetchFn;
  }

  /** GET /healthz — resolves when the service is alive. */
  async health(signal?: AbortSignal): Promise<{ status: string }> {
    return this.request("GET", "/healthz", undefined, signal);
  }

  /** GET /readyz — rejects with code "not_ready" until a program loads. */
  async ready(signal?: AbortSignal): Promise<{ status: string }> {
    return this.request("GET", "/readyz", undefined, signal);
  }

  /** GET /v1/decisions — sorted decision IDs in the active program. */
  async listDecisions(signal?: AbortSignal): Promise<string[]> {
    const body = await this.request<{ decisions: string[] }>("GET", "/v1/decisions", undefined, signal);
    return body.decisions;
  }

  /** POST /v1/decisions/{id}/evaluate */
  async evaluate(decisionId: string, input: JsonObject, options: EvaluateOptions = {}): Promise<DecisionResult> {
    return this.request("POST", `/v1/decisions/${encodeURIComponent(decisionId)}/evaluate`, {
      input,
      include_explain: options.includeExplain,
      counterfactuals: options.counterfactuals,
      strict: options.strict,
    }, options.signal);
  }

  /** POST /v1/decisions/{id}/evaluate with gates and/or platform features. */
  async evaluateWithExtras(
    decisionId: string,
    input: JsonObject,
    options: EvaluateOptions = {},
  ): Promise<EvaluateWithExtras> {
    return this.request("POST", `/v1/decisions/${encodeURIComponent(decisionId)}/evaluate`, {
      input,
      include_explain: options.includeExplain,
      include_gates: options.includeGates ?? true,
      include_features: options.includeFeatures,
      counterfactuals: options.counterfactuals,
      strict: options.strict,
      bundle: options.bundle,
    }, options.signal);
  }

  /** POST /v1/decisions/{id}/explain — evaluate with the explain trace on. */
  async explain(decisionId: string, input: JsonObject, options: EvaluateOptions = {}): Promise<DecisionResult> {
    return this.request("POST", `/v1/decisions/${encodeURIComponent(decisionId)}/explain`, {
      input,
      counterfactuals: options.counterfactuals,
      strict: options.strict,
    }, options.signal);
  }

  /** POST /v1/decisions/{id}/batch with inline cases. */
  async batch(decisionId: string, cases: BatchCase[], signal?: AbortSignal): Promise<BatchReport> {
    return this.request("POST", `/v1/decisions/${encodeURIComponent(decisionId)}/batch`, { cases }, signal);
  }

  /** POST /v1/decisions/{id}/batch against a dataset declared in the program. */
  async batchDataset(decisionId: string, dataset: string, signal?: AbortSignal): Promise<BatchReport> {
    return this.request("POST", `/v1/decisions/${encodeURIComponent(decisionId)}/batch`, { dataset }, signal);
  }

  /**
   * Evaluate with gates for the decision's bundle and return just the gate
   * report. (The service exposes gates through evaluate; there is no
   * standalone gates endpoint.)
   */
  async gates(decisionId: string, input: JsonObject, bundle?: string, signal?: AbortSignal): Promise<GateReport> {
    const extras = await this.evaluateWithExtras(decisionId, input, { includeGates: true, bundle, signal });
    if (!extras.gates) {
      throw new BCLServiceError(200, "missing_gates", "service response did not include a gate report");
    }
    return extras.gates;
  }

  private async request<T>(method: string, path: string, body: unknown, signal?: AbortSignal): Promise<T> {
    const response = await this.fetchFn(this.baseUrl + path, {
      method,
      headers: {
        ...this.headers,
        ...(body === undefined ? {} : { "Content-Type": "application/json" }),
        Accept: "application/json",
      },
      body: body === undefined ? undefined : JSON.stringify(body),
      signal,
    });
    let envelope: { api_version?: number; result?: T; error?: { code?: string; message?: string } };
    try {
      envelope = (await response.json()) as typeof envelope;
    } catch {
      throw new BCLServiceError(response.status, "invalid_response", `service returned non-JSON (HTTP ${response.status})`);
    }
    if (!response.ok || envelope.error) {
      throw new BCLServiceError(
        response.status,
        envelope.error?.code ?? "http_error",
        envelope.error?.message ?? `HTTP ${response.status}`,
      );
    }
    return envelope.result as T;
  }
}

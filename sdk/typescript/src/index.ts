export type DecisionInput = Record<string, unknown>;

export class BCLAPIError extends Error {
  constructor(
    message: string,
    public readonly status: number,
    public readonly code: string,
  ) {
    super(message);
    this.name = "BCLAPIError";
  }
}

type Envelope<T> = {
  api_version: number;
  result?: T;
  error?: { code?: string; message?: string };
};

export class BCLClient {
  private readonly baseURL: string;

  constructor(
    baseURL: string,
    private readonly options: { token?: string; fetch?: typeof fetch } = {},
  ) {
    this.baseURL = baseURL.replace(/\/+$/, "");
  }

  async decisions(): Promise<string[]> {
    return this.request("GET", "/v1/decisions");
  }

  async evaluate<T = Record<string, unknown>>(
    decision: string,
    input: DecisionInput,
    options: Record<string, unknown> = {},
  ): Promise<T> {
    return this.request("POST", `/v1/decisions/${encodeURIComponent(decision)}/evaluate`, { input, ...options });
  }

  async explain<T = Record<string, unknown>>(
    decision: string,
    input: DecisionInput,
    options: Record<string, unknown> = {},
  ): Promise<T> {
    return this.request("POST", `/v1/decisions/${encodeURIComponent(decision)}/explain`, { input, ...options });
  }

  async batch<T = Record<string, unknown>>(
    decision: string,
    request: { cases?: Array<Record<string, unknown>>; dataset?: string },
  ): Promise<T> {
    return this.request("POST", `/v1/decisions/${encodeURIComponent(decision)}/batch`, request);
  }

  private async request<T>(method: string, path: string, body?: unknown): Promise<T> {
    const headers: Record<string, string> = { Accept: "application/json" };
    if (body !== undefined) headers["Content-Type"] = "application/json";
    if (this.options.token) headers.Authorization = `Bearer ${this.options.token}`;
    const fetcher = this.options.fetch ?? fetch;
    let response: Response;
    try {
      response = await fetcher(`${this.baseURL}${path}`, {
        method,
        headers,
        body: body === undefined ? undefined : JSON.stringify(body),
      });
    } catch (error) {
      throw new BCLAPIError(String(error), 0, "connection_error");
    }
    let envelope: Envelope<T>;
    try {
      envelope = (await response.json()) as Envelope<T>;
    } catch {
      throw new BCLAPIError("service returned invalid JSON", response.status, "protocol_error");
    }
    if (!response.ok) {
      throw new BCLAPIError(
        envelope.error?.message ?? response.statusText,
        response.status,
        envelope.error?.code ?? "http_error",
      );
    }
    if (envelope.api_version !== 1) {
      throw new BCLAPIError("unsupported BCL API envelope", response.status, "protocol_error");
    }
    return envelope.result as T;
  }
}

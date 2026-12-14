/** Token management for Akashi API authentication. */
import { TokenExpiredError } from "./errors.js";
export class TokenManager {
    baseUrl;
    agentId;
    apiKey;
    timeoutMs;
    token = "";
    expiresAt = 0;
    refreshMarginMs = 30_000;
    refreshPromise = null;
    constructor(baseUrl, agentId, apiKey, timeoutMs) {
        this.baseUrl = baseUrl;
        this.agentId = agentId;
        this.apiKey = apiKey;
        this.timeoutMs = timeoutMs;
    }
    /** Return a valid token, refreshing if necessary.
     *  Concurrent callers share a single in-flight refresh to avoid redundant
     *  token requests. An optional AbortSignal lets callers bail out of waiting
     *  without cancelling the shared refresh (which other callers may need). */
    async getToken(signal) {
        if (this.token && Date.now() < this.expiresAt - this.refreshMarginMs) {
            return this.token;
        }
        if (!this.refreshPromise) {
            this.refreshPromise = this.refresh().finally(() => {
                this.refreshPromise = null;
            });
        }
        if (signal) {
            // Honour caller's abort signal without cancelling the shared refresh.
            await Promise.race([
                this.refreshPromise,
                new Promise((_, reject) => {
                    if (signal.aborted) {
                        reject(signal.reason ?? new DOMException("Aborted", "AbortError"));
                        return;
                    }
                    signal.addEventListener("abort", () => {
                        reject(signal.reason ?? new DOMException("Aborted", "AbortError"));
                    }, { once: true });
                }),
            ]);
        }
        else {
            await this.refreshPromise;
        }
        return this.token;
    }
    async refresh() {
        const resp = await fetch(`${this.baseUrl}/auth/token`, {
            method: "POST",
            headers: { "Content-Type": "application/json" },
            body: JSON.stringify({
                agent_id: this.agentId,
                api_key: this.apiKey,
            }),
            signal: AbortSignal.timeout(this.timeoutMs),
        });
        if (!resp.ok) {
            let detail = "";
            try {
                const errBody = (await resp.json());
                if (errBody.error?.message) {
                    detail = errBody.error.message;
                }
            }
            catch {
                // Response may not be JSON; fall through to status-only message.
            }
            const suffix = detail || resp.statusText || String(resp.status);
            if (resp.status === 401) {
                throw new TokenExpiredError(`Token refresh failed (${resp.status}): ${suffix}`);
            }
            throw new Error(`Token refresh failed (${resp.status}): ${suffix}`);
        }
        const body = (await resp.json());
        this.token = body.data.token;
        this.expiresAt = new Date(body.data.expires_at).getTime();
    }
}
//# sourceMappingURL=auth.js.map
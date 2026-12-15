/** Token management for Akashi API authentication. */
export declare class TokenManager {
    private readonly baseUrl;
    private readonly agentId;
    private readonly apiKey;
    private readonly timeoutMs;
    private token;
    private expiresAt;
    private readonly refreshMarginMs;
    private refreshPromise;
    constructor(baseUrl: string, agentId: string, apiKey: string, timeoutMs: number);
    /** Return a valid token, refreshing if necessary.
     *  Concurrent callers share a single in-flight refresh to avoid redundant
     *  token requests. An optional AbortSignal lets callers bail out of waiting
     *  without cancelling the shared refresh (which other callers may need). */
    getToken(signal?: AbortSignal): Promise<string>;
    private refresh;
}
//# sourceMappingURL=auth.d.ts.map
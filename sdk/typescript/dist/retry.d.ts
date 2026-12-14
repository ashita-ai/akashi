export declare const DEFAULT_MAX_RETRIES = 3;
export declare const DEFAULT_RETRY_BASE_DELAY_MS = 500;
/** Returns true for status codes that should trigger a retry (429, 5xx). */
export declare function isRetryableStatus(code: number): boolean;
/**
 * Compute the retry delay with exponential backoff and ±25% jitter.
 * Respects Retry-After when it exceeds the calculated delay.
 */
export declare function retryDelayMs(attempt: number, baseDelayMs: number, retryAfterMs?: number): number;
/** Parse integer seconds from a Retry-After header value. Returns 0 on failure. */
export declare function parseRetryAfter(header: string | null | undefined): number;
/** Throw if the response body exceeds 10 MiB. */
export declare function checkResponseSize(contentLength: string | null): void;
/** Sleep for the given number of milliseconds. Respects AbortSignal. */
export declare function sleep(ms: number, signal?: AbortSignal): Promise<void>;
//# sourceMappingURL=retry.d.ts.map
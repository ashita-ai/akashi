/** Base error for all Akashi SDK errors. */
export class AkashiError extends Error {
    statusCode;
    constructor(message, statusCode) {
        super(message);
        this.statusCode = statusCode;
        this.name = "AkashiError";
    }
}
/** Raised when authentication fails (401). */
export class AuthenticationError extends AkashiError {
    constructor(message = "Authentication failed") {
        super(message, 401);
        this.name = "AuthenticationError";
    }
}
/** Raised when the JWT token has expired and could not be refreshed. */
export class TokenExpiredError extends AuthenticationError {
    constructor(message = "Token expired") {
        super(message);
        this.name = "TokenExpiredError";
    }
}
/** Raised when the agent lacks permission (403). */
export class AuthorizationError extends AkashiError {
    constructor(message = "Insufficient permissions") {
        super(message, 403);
        this.name = "AuthorizationError";
    }
}
/** Raised when a requested resource does not exist (404). */
export class NotFoundError extends AkashiError {
    constructor(message = "Resource not found") {
        super(message, 404);
        this.name = "NotFoundError";
    }
}
/** Raised when the server rejects input as invalid (400). */
export class ValidationError extends AkashiError {
    constructor(message = "Bad request") {
        super(message, 400);
        this.name = "ValidationError";
    }
}
/** Raised on duplicate or conflicting resources (409). */
export class ConflictError extends AkashiError {
    constructor(message = "Conflict") {
        super(message, 409);
        this.name = "ConflictError";
    }
}
/** Raised when the client is rate-limited (429). */
export class RateLimitError extends AkashiError {
    constructor(message = "Rate limit exceeded") {
        super(message, 429);
        this.name = "RateLimitError";
    }
}
/** Raised on unexpected server-side errors (5xx). */
export class ServerError extends AkashiError {
    constructor(statusCode, message = "Server error") {
        super(message, statusCode);
        this.name = "ServerError";
    }
}
//# sourceMappingURL=errors.js.map
package mcp

import (
	"context"

	"github.com/google/uuid"
	mcpserver "github.com/mark3labs/mcp-go/server"
)

type stdioSessionKey struct{}

// WithStdioSession assigns an independent ID to one stdio connection.
// Call once from the transport's context hook, before handling requests.
// mcp-go uses the literal "stdio" across connections, so it cannot identify
// a work session in a persistent database.
func WithStdioSession(ctx context.Context) context.Context {
	return context.WithValue(ctx, stdioSessionKey{}, uuid.New())
}

// decisionSession returns the UUID used for both trace and session reads.
// Other transports keep their existing session IDs when they are UUIDs.
func decisionSession(ctx context.Context) (id *uuid.UUID, stdio bool) {
	if local, ok := ctx.Value(stdioSessionKey{}).(uuid.UUID); ok {
		return &local, true
	}
	if session := mcpserver.ClientSessionFromContext(ctx); session != nil {
		if parsed, err := uuid.Parse(session.SessionID()); err == nil {
			return &parsed, false
		}
	}
	return nil, false
}

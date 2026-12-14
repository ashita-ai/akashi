package testutil

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
)

type pendingPort struct {
	testcontainers.Container
	attempts int
	cancel   context.CancelFunc
}

func (p *pendingPort) PortEndpoint(_ context.Context, port, scheme string) (string, error) {
	p.attempts++
	if p.attempts == 2 {
		p.cancel()
	}
	return "", errors.New("port not yet published")
}

func TestBootstrapRetriesPendingPortUntilCanceled(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	container := &pendingPort{cancel: cancel}
	_, err := bootstrapPostgres(ctx, container)
	require.ErrorIs(t, err, context.Canceled)
	require.ErrorContains(t, err, "port not yet published")
	require.Equal(t, 2, container.attempts)
}

package containers

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"strings"
	"testing"
	"testing/synctest"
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

type partialContainer struct {
	testcontainers.Container
	terminated int
}

func (c *partialContainer) Terminate(context.Context, ...testcontainers.TerminateOption) error {
	c.terminated++
	return nil
}

func TestStartHandlesReaperHandoff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		first, second, ready := &partialContainer{}, &partialContainer{}, &partialContainer{}
		attempts := 0
		got, err := start(t.Context(), func() (testcontainers.Container, error) {
			attempts++
			switch attempts {
			case 1:
				return first, errors.New(`create container: reaper: from container "c3de5026": wait for reaper c3de5026: unexpected container status "removing"`)
			case 2:
				return second, errors.New(`the container name "/reaper_abcd" is already in use`)
			default:
				return ready, nil
			}
		})
		require.NoError(t, err)
		require.Same(t, ready, got)
		require.Equal(t, 3, attempts)
		require.Equal(t, 1, first.terminated)
		require.Equal(t, 1, second.terminated)
		require.Zero(t, ready.terminated)
	})
}

func TestStartStopsAfterRepeatedReaperFailures(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		failure := errors.New(`wait for reaper ffffffff: unexpected container status "removing"`)
		attempts := 0
		_, err := start(t.Context(), func() (testcontainers.Container, error) {
			attempts++
			return nil, failure
		})
		require.ErrorIs(t, err, failure)
		require.Equal(t, 5, attempts)
	})
}

func TestStartRejectsUnrelatedFailures(t *testing.T) {
	for _, msg := range []string{
		`wait for reaper ffffffff: unexpected container status "exited"`,
		`wait for postgres: unexpected container status "removing"`,
		`the container name "/postgres" is already in use`,
		"port is already in use",
	} {
		container := &partialContainer{}
		failure := errors.New(msg)
		got, err := start(t.Context(), func() (testcontainers.Container, error) {
			return container, failure
		})
		require.ErrorIs(t, err, failure)
		require.Nil(t, got)
		require.Equal(t, 1, container.terminated)
	}
}

func TestStartStopsOnCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	container := &partialContainer{}
	_, err := start(ctx, func() (testcontainers.Container, error) {
		cancel()
		return container, errors.New(`wait for reaper ffffffff: unexpected container status "removing"`)
	})
	require.ErrorIs(t, err, context.Canceled)
	require.Equal(t, 1, container.terminated)
}

// The child processes share a parent, just like packages in a Go test run.
// Verify the ID read by the library, which caches its first configuration.
func TestSessionPerProcess(t *testing.T) {
	const key = "TESTCONTAINERS_SESSION_ID"
	if os.Getenv("AKASHI_TEST_SESSION_CHILD") == "1" {
		require.NoError(t, configureSession())
		id := testcontainers.SessionID()
		require.NotEmpty(t, id)
		require.Equal(t, os.Getenv(key), id)
		require.NoError(t, configureSession())
		require.Equal(t, id, os.Getenv(key))
		t.Log("session=" + id)
		return
	}
	exe, err := os.Executable()
	require.NoError(t, err)
	child := func(id string) string {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), exe, "-test.run=^TestSessionPerProcess$", "-test.v")
		cmd.Env = append(os.Environ(), "AKASHI_TEST_SESSION_CHILD=1", key+"="+id)
		output, err := cmd.CombinedOutput()
		require.NoError(t, err, "%s", output)
		_, result, ok := strings.Cut(string(output), "session=")
		require.True(t, ok)
		return strings.Fields(result)[0]
	}
	require.NotEqual(t, child(""), child(""))
	require.Equal(t, "explicit-session", child("explicit-session"))
}

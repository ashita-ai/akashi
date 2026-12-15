//go:build !lite && integration

package server_test

import (
	"context"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/ashita-ai/akashi/internal/auth"
	"github.com/ashita-ai/akashi/internal/ctxutil"
	"github.com/ashita-ai/akashi/internal/model"
	"github.com/ashita-ai/akashi/internal/server"
	"github.com/ashita-ai/akashi/internal/testutil"
)

type disconnectAfterReplay struct {
	*httptest.ResponseRecorder
	cancel context.CancelFunc
}

func (w *disconnectAfterReplay) Flush() {
	w.ResponseRecorder.Flush()
	w.cancel()
}

func TestConflictReplayAfterRestart(t *testing.T) {
	// Start with fresh handlers, subscriber channels and broker state for
	// every request. LISTEN is deliberately offline during both inserts.
	connect := func(lastID string, claims *auth.Claims) string {
		t.Helper()
		logger := testutil.TestLogger()
		h := server.NewHandlers(server.HandlersDeps{DB: testDB, Broker: server.NewBroker(testDB, logger), Logger: logger})
		ctx, cancel := context.WithCancel(ctxutil.WithClaims(t.Context(), claims))
		defer cancel()
		req := httptest.NewRequestWithContext(ctx, "GET", "/v1/subscribe", nil)
		req.Header.Set("Last-Event-ID", lastID)
		w := &disconnectAfterReplay{httptest.NewRecorder(), cancel}
		h.HandleSubscribe(w, req)
		require.Equal(t, 200, w.Code)
		return w.Body.String()
	}
	admin := &auth.Claims{AgentID: "admin", Role: model.RoleAdmin}
	initial := connect("", admin)
	cursor := strings.TrimSpace(strings.TrimPrefix(initial, "id: "))
	_, err := uuid.Parse(cursor)
	require.NoError(t, err)
	_, _, a := seedConflict(t)
	_, _, b := seedConflict(t)
	frames := connect(cursor, admin)
	require.Equal(t, 2, strings.Count(frames, "event: akashi_conflicts"))
	require.Contains(t, frames, a.String())
	require.Contains(t, frames, b.String())
	lines := strings.Split(frames, "\n")
	next := strings.TrimPrefix(lines[0], "id: ")
	partial := connect(next, admin)
	require.NotContains(t, partial, a.String())
	require.Contains(t, partial, b.String())
	last := strings.TrimPrefix(strings.Split(partial, "\n")[0], "id: ")
	require.Empty(t, connect(last, admin))
	other := connect(next, &auth.Claims{AgentID: "admin", Role: model.RoleAdmin, OrgID: uuid.New()})
	require.NotContains(t, other, b.String())
	require.Contains(t, other, "event: akashi_resync")
	restricted := connect(cursor, &auth.Claims{AgentID: "unrelated", Role: model.RoleAgent})
	require.NotContains(t, restricted, "event: akashi_conflicts")

	// A stale client must refresh its snapshot instead of silently missing
	// the expired range or replaying a misleading partial history.
	_, err = testDB.Pool().Exec(t.Context(), `UPDATE conflict_notifications
		SET created_at=now()-interval '31 days' WHERE org_id=$1 AND event_id=$2`, uuid.Nil, next)
	require.NoError(t, err)
	require.NoError(t, testDB.PruneConflictNotifications(t.Context(), uuid.Nil))
	for _, invalid := range []string{next, "malformed-cursor"} {
		require.Equal(t, "id: "+last+"\nevent: akashi_resync\ndata: {}\n\n", connect(invalid, admin))
	}
	_, _, fresh := seedConflict(t)
	continued := connect(last, admin)
	require.Equal(t, 1, strings.Count(continued, "event: akashi_conflicts"))
	require.Contains(t, continued, fresh.String())
	require.NotContains(t, continued, b.String())
}

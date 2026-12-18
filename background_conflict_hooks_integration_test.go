//go:build !lite && integration

package akashi

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/ashita-ai/akashi/internal/config"
	"github.com/ashita-ai/akashi/internal/model"
	"github.com/ashita-ai/akashi/internal/storage"
	"github.com/ashita-ai/akashi/internal/testutil"
)

// Exercise the same public hook adapter and durable queue as an embedded app.
type conflictHookFunc func(context.Context, Conflict) error

func (f conflictHookFunc) OnConflictDetected(ctx context.Context, c Conflict) error {
	return f(ctx, c)
}

func (conflictHookFunc) OnDecisionTraced(context.Context, Decision) error { return nil }

func hookApp(db *storage.DB, hooks ...conflictHookFunc) *App {
	a := &App{
		cfg:    config.Config{ConflictRefreshInterval: 200 * time.Millisecond},
		db:     db,
		logger: discardLogger(),
	}
	for _, hook := range hooks {
		a.decisionHooks = append(a.decisionHooks, &decisionHookAdapter{hook: hook})
	}
	return a
}

// Stop waits for in-flight callbacks and acknowledgements. Cancel on test
// failure too, so the pool is never closed under a running worker.
func startHookWorker(t *testing.T, app *App) func() {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		app.conflictRefreshLoop(ctx)
	}()
	stop := func() {
		cancel()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Fatal("hook worker did not drain")
		}
	}
	t.Cleanup(stop)
	return stop
}

func hookOrg(t *testing.T, db *storage.DB) uuid.UUID {
	t.Helper()
	org := uuid.New()
	_, err := db.Pool().Exec(t.Context(), `INSERT INTO organizations(id,name,slug) VALUES ($1,$2,$2)`, org, org.String())
	require.NoError(t, err)
	return org
}

type hookDelivery struct {
	org, conflict, event uuid.UUID
}

// Let the database trigger create the event, rather than seeding the journal.
func publishHookConflict(t *testing.T, db *storage.DB, org uuid.UUID) hookDelivery {
	t.Helper()
	ctx := t.Context()
	decision := func(agent string) model.Decision {
		run, err := db.CreateRun(ctx, model.CreateRunRequest{AgentID: agent, OrgID: org})
		require.NoError(t, err)
		d, err := db.CreateDecision(ctx, model.Decision{OrgID: org, RunID: run.ID, AgentID: agent, DecisionType: "architecture", Outcome: "use " + agent, Confidence: 0.9})
		require.NoError(t, err)
		return d
	}
	a, b := decision("hook-a"), decision("hook-b")
	explanation := "Decision evidence from " + a.Outcome + " disagrees with " + b.Outcome
	id, err := db.InsertScoredConflict(ctx, model.DecisionConflict{
		OrgID: org, ConflictKind: model.ConflictKindCrossAgent, Explanation: &explanation,
		DecisionAID: a.ID, DecisionBID: b.ID, AgentA: a.AgentID, AgentB: b.AgentID,
		DecisionTypeA: a.DecisionType, DecisionTypeB: b.DecisionType, OutcomeA: a.Outcome, OutcomeB: b.Outcome,
	})
	require.NoError(t, err)
	head, err := db.ConflictNotificationHead(ctx, org)
	require.NoError(t, err)
	require.NotEqual(t, uuid.Nil, head.EventID)
	return hookDelivery{org, id, head.EventID}
}

func waitHookDeliveries(t *testing.T, db *storage.DB, org uuid.UUID, want int) {
	t.Helper()
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		var delivered int
		err := db.Pool().QueryRow(t.Context(), `SELECT count(*) FROM conflict_notifications
			WHERE org_id=$1 AND hook_delivered_at IS NOT NULL`, org).Scan(&delivered)
		require.NoError(c, err)
		require.Equal(c, want, delivered)
	}, 12*time.Second, 25*time.Millisecond)
}

func TestConflictHookDispatch(t *testing.T) {
	tc := testutil.MustStartTimescaleDB()
	t.Cleanup(tc.Terminate)
	db, err := tc.NewTestDB(t.Context(), testutil.TestLogger())
	require.NoError(t, err)
	t.Cleanup(func() { db.Close(context.Background()) })
	ctx := t.Context()
	require.Equal(t, uuid.Nil, ConflictEventID(ctx))

	t.Run("retry a failed group under the same event ID", func(t *testing.T) {
		org := hookOrg(t, db)
		want := publishHookConflict(t, db, org)
		var seen []hookDelivery
		record := func(ctx context.Context, c Conflict) error {
			seen = append(seen, hookDelivery{c.OrgID, c.ID, ConflictEventID(ctx)})
			return nil
		}
		// Drive three failed attempts deterministically, including a shutdown
		// after the callback side effect but before the database acknowledgement.
		for i, fail := range []conflictHookFunc{
			func(context.Context, Conflict) error { return errors.New("hook unavailable") },
			func(context.Context, Conflict) error { panic("hook unavailable") },
			nil,
		} {
			id, c, err := db.ClaimConflictHook(ctx, org)
			require.NoError(t, err)
			require.NotNil(t, c)
			require.Equal(t, want.event, id)
			attempt, cancel := context.WithCancel(ctx)
			if fail == nil {
				fail = func(context.Context, Conflict) error { cancel(); return nil }
			}
			hookApp(db, fail, record).deliverConflictHook(attempt, id, *c)
			cancel()
			require.Len(t, seen, i+1, "one bad hook must not suppress later callbacks")
			require.Equal(t, want, seen[i])
			var attempts int
			// Advance only this lease without sleeping through exponential backoff.
			err = db.Pool().QueryRow(ctx, `UPDATE conflict_notifications SET hook_retry_at=now()
				WHERE org_id=$1 AND event_id=$2 AND hook_delivered_at IS NULL AND hook_retry_at>now()
				RETURNING hook_attempts`, org, id).Scan(&attempts)
			require.NoError(t, err)
			require.Equal(t, i+1, attempts)
		}
		stop := startHookWorker(t, hookApp(db, record))
		waitHookDeliveries(t, db, org, 1)
		stop()
		require.Equal(t, []hookDelivery{want, want, want, want}, seen)
	})

	t.Run("retry delays double up to one hour", func(t *testing.T) {
		org := hookOrg(t, db)
		want := publishHookConflict(t, db, org)
		for i, minutes := range []int{1, 2, 4, 8, 16, 32, 60, 60} {
			// Expire only this event. Bracket the claim with database times
			// so the test needs neither sleeps nor a synchronized client clock.
			var before time.Time
			err := db.Pool().QueryRow(ctx, `UPDATE conflict_notifications SET hook_retry_at=now()
				WHERE org_id=$1 AND event_id=$2 AND hook_delivered_at IS NULL
				RETURNING clock_timestamp()`, org, want.event).Scan(&before)
			require.NoError(t, err)
			id, claimed, err := db.ClaimConflictHook(ctx, org)
			require.NoError(t, err)
			require.NotNil(t, claimed)
			require.Equal(t, want.event, id)
			var attempts int
			var retry, after time.Time
			err = db.Pool().QueryRow(ctx, `SELECT hook_attempts, hook_retry_at, clock_timestamp()
				FROM conflict_notifications WHERE org_id=$1 AND event_id=$2`, org, id).Scan(&attempts, &retry, &after)
			require.NoError(t, err)
			require.Equal(t, i+1, attempts)
			delay := time.Duration(minutes) * time.Minute
			require.WithinRange(t, retry, before.Add(delay), after.Add(delay), "attempt %d", attempts)
		}
		require.NoError(t, db.CompleteConflictHook(ctx, org, want.event))
	})

	t.Run("failed payload read does not strand a lease", func(t *testing.T) {
		org := hookOrg(t, db)
		want := publishHookConflict(t, db, org)
		// Infinity is valid in PostgreSQL but cannot be scanned into time.Time.
		// Fail after the lease update, then retry without advancing the clock.
		_, err := db.Pool().Exec(ctx, `UPDATE scored_conflicts SET detected_at='infinity' WHERE org_id=$1 AND id=$2`, org, want.conflict)
		require.NoError(t, err)
		_, _, err = db.ClaimConflictHook(ctx, org)
		require.ErrorContains(t, err, "scan conflict")
		_, err = db.Pool().Exec(ctx, `UPDATE scored_conflicts SET detected_at=now() WHERE org_id=$1 AND id=$2`, org, want.conflict)
		require.NoError(t, err)
		event, claimed, err := db.ClaimConflictHook(ctx, org)
		require.NoError(t, err)
		require.NotNil(t, claimed)
		require.Equal(t, want.event, event)
		require.NoError(t, db.CompleteConflictHook(ctx, org, event))
	})

	t.Run("two instances race then restart", func(t *testing.T) {
		org := hookOrg(t, db)
		other := hookOrg(t, db)
		var want []hookDelivery
		for range maxConcurrentConflictHooks + 1 {
			want = append(want, publishHookConflict(t, db, org))
		}
		want = append(want, publishHookConflict(t, db, other))
		// More blocked callbacks than one worker can dispatch guarantee
		// that both workers must claim events before this barrier releases.
		ready := make(chan struct{}, len(want))
		release := make(chan struct{})
		var mu sync.Mutex
		var seen []hookDelivery
		record := func(ctx context.Context, c Conflict) error {
			mu.Lock()
			seen = append(seen, hookDelivery{c.OrgID, c.ID, ConflictEventID(ctx)})
			mu.Unlock()
			select {
			case ready <- struct{}{}:
			case <-ctx.Done():
				return ctx.Err()
			}
			select {
			case <-release:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		first := startHookWorker(t, hookApp(db, record))
		second := startHookWorker(t, hookApp(db, record))
		timer := time.NewTimer(8 * time.Second)
		defer timer.Stop()
		for range want {
			select {
			case <-ready:
			case <-timer.C:
				t.Fatal("concurrent workers did not fill both queues")
			}
		}
		close(release)
		waitHookDeliveries(t, db, org, len(want)-1)
		waitHookDeliveries(t, db, other, 1)
		first()
		second()
		require.ElementsMatch(t, want, seen)

		// Updating detection time does not constitute a second opening.
		// A genuine reopening must be dispatched even after a restart.
		for _, status := range []string{"open", "resolved", "open"} {
			_, err := db.Pool().Exec(ctx, `UPDATE scored_conflicts SET detected_at=now(),status=$3 WHERE org_id=$1 AND id=$2`, org, want[0].conflict, status)
			require.NoError(t, err)
		}
		next, err := db.ConflictNotificationHead(ctx, org)
		require.NoError(t, err)
		require.NotEqual(t, want[0].event, next.EventID)
		seen = nil
		stop := startHookWorker(t, hookApp(db, record))
		waitHookDeliveries(t, db, org, len(want))
		stop()
		require.Equal(t, []hookDelivery{{org, want[0].conflict, next.EventID}}, seen)
	})

	t.Run("a busy organization cannot take every slot before the next gets a turn", func(t *testing.T) {
		busy, quiet := hookOrg(t, db), hookOrg(t, db)
		// The database lists organizations in UUID order.
		if busy.String() > quiet.String() {
			busy, quiet = quiet, busy
		}
		for range maxConcurrentConflictHooks {
			publishHookConflict(t, db, busy)
		}
		want := publishHookConflict(t, db, quiet)
		ready := make(chan hookDelivery, maxConcurrentConflictHooks)
		release := make(chan struct{})
		stop := startHookWorker(t, hookApp(db, func(ctx context.Context, c Conflict) error {
			select {
			case ready <- hookDelivery{c.OrgID, c.ID, ConflictEventID(ctx)}:
			case <-ctx.Done():
				return ctx.Err()
			}
			select {
			case <-release:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		}))
		var first []hookDelivery
		timer := time.NewTimer(8 * time.Second)
		defer timer.Stop()
		for range maxConcurrentConflictHooks {
			select {
			case h := <-ready:
				first = append(first, h)
			case <-timer.C:
				t.Fatalf("only %d callbacks started before deadline", len(first))
			}
		}
		close(release)
		waitHookDeliveries(t, db, quiet, 1)
		waitHookDeliveries(t, db, busy, maxConcurrentConflictHooks)
		stop()
		assert.Contains(t, first, want, "later organization waited behind a full pool of blocked hooks")
	})

	t.Run("a blocked agent state refresh does not block delivery", func(t *testing.T) {
		org := hookOrg(t, db)
		want := publishHookConflict(t, db, org)
		// Hold the materialized view's refresh lock through delivery.
		tx, err := db.Pool().Begin(ctx)
		require.NoError(t, err)
		defer func() { require.NoError(t, tx.Rollback(context.Background())) }()
		_, err = tx.Exec(ctx, "REFRESH MATERIALIZED VIEW CONCURRENTLY agent_current_state")
		require.NoError(t, err)
		var seen []hookDelivery
		stop := startHookWorker(t, hookApp(db, func(ctx context.Context, c Conflict) error {
			seen = append(seen, hookDelivery{c.OrgID, c.ID, ConflictEventID(ctx)})
			return nil
		}))
		waitHookDeliveries(t, db, org, 1)
		stop()
		require.Equal(t, []hookDelivery{want}, seen)
	})

	t.Run("without hooks only expired cursors are pruned", func(t *testing.T) {
		org := hookOrg(t, db)
		expired := publishHookConflict(t, db, org)
		fresh := publishHookConflict(t, db, org)
		_, err := db.Pool().Exec(ctx, `UPDATE conflict_notifications SET created_at=now()-interval '31 days' WHERE org_id=$1 AND event_id=$2`, org, expired.event)
		require.NoError(t, err)
		stop := startHookWorker(t, hookApp(db))
		require.EventuallyWithT(t, func(c *assert.CollectT) {
			_, found, err := db.ConflictNotificationPosition(ctx, org, expired.event)
			require.NoError(c, err)
			require.False(c, found)
		}, 12*time.Second, 25*time.Millisecond)
		stop()
		id, c, err := db.ClaimConflictHook(ctx, org)
		require.NoError(t, err)
		require.NotNil(t, c)
		require.Equal(t, fresh.event, id)
		require.NoError(t, db.CompleteConflictHook(ctx, org, id))
	})

	t.Run("do not deliver stale explanations after erasure", func(t *testing.T) {
		org := hookOrg(t, db)
		erased := publishHookConflict(t, db, org)
		c, err := db.GetConflict(ctx, erased.conflict, org)
		require.NoError(t, err)
		require.NotNil(t, c)
		_, err = db.EraseDecision(ctx, org, c.DecisionAID, "test", "admin", nil)
		require.NoError(t, err)
		live := publishHookConflict(t, db, org)
		id, claimed, err := db.ClaimConflictHook(ctx, org)
		require.NoError(t, err)
		require.NotNil(t, claimed)
		require.Equal(t, live.event, id, "an erased conflict must be skipped without starving later deliveries")
	})

	t.Run("reopen between claim and hydration", func(t *testing.T) {
		org := hookOrg(t, db)
		first := publishHookConflict(t, db, org)
		// Force a reopen after the candidate SELECT and before the app
		// reads the conflict. A trigger makes the race deterministic.
		_, err := db.Pool().Exec(ctx, `
			CREATE FUNCTION test_hook_reopen() RETURNS trigger LANGUAGE plpgsql AS $$
			BEGIN
			  UPDATE scored_conflicts SET status='resolved' WHERE org_id=NEW.org_id AND id=NEW.conflict_id;
			  UPDATE scored_conflicts SET status='open' WHERE org_id=NEW.org_id AND id=NEW.conflict_id;
			  RETURN NEW;
			END;
			$$;
			CREATE TRIGGER test_hook_reopen AFTER UPDATE OF hook_attempts ON conflict_notifications
			  FOR EACH ROW WHEN (NEW.position=1 AND NEW.hook_attempts=1)
			  EXECUTE FUNCTION test_hook_reopen();`)
		require.NoError(t, err)
		t.Cleanup(func() {
			_, err := db.Pool().Exec(ctx, `DROP TRIGGER test_hook_reopen ON conflict_notifications; DROP FUNCTION test_hook_reopen()`)
			require.NoError(t, err)
		})
		id, claimed, err := db.ClaimConflictHook(ctx, org)
		require.NoError(t, err)
		require.Nil(t, claimed, "a stale lease must not pick up details of a newer opening")
		require.Equal(t, uuid.Nil, id)
		current, err := db.ConflictNotificationHead(ctx, org)
		require.NoError(t, err)
		require.NotEqual(t, first.event, current.EventID)
		id, claimed, err = db.ClaimConflictHook(ctx, org)
		require.NoError(t, err)
		require.NotNil(t, claimed)
		require.Equal(t, current.EventID, id)
		require.Equal(t, first.conflict, claimed.ID)
	})
}

//go:build !lite && integration

package storage_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/ashita-ai/akashi/internal/model"
	"github.com/ashita-ai/akashi/internal/storage"
)

func TestRetentionPreservesErasureAndHolds(t *testing.T) {
	ctx := t.Context()
	agent := "purge-" + uuid.NewString()
	run, err := testDB.CreateRun(ctx, model.CreateRunRequest{AgentID: agent})
	require.NoError(t, err)

	now := time.Now().UTC()
	old := now.Add(-time.Hour)
	var erasedID, heldID uuid.UUID
	for _, kind := range []string{"erase", "hold", "purge-a", "purge-b"} {
		created := old
		if kind == "hold" {
			created = now
		}
		d, err := testDB.CreateDecision(ctx, model.Decision{
			RunID: run.ID, AgentID: agent, DecisionType: kind,
			Outcome: "test", Confidence: 0.8, CreatedAt: created,
		})
		require.NoError(t, err)
		require.NoError(t, testDB.CreateAlternativesBatch(ctx, []model.Alternative{{DecisionID: d.ID, Label: "other"}}))
		require.NoError(t, testDB.CreateEvidenceBatch(ctx, []model.Evidence{{
			DecisionID: d.ID, OrgID: d.OrgID, SourceType: model.SourceDocument, Content: "source",
		}}))
		require.NoError(t, testDB.InsertClaims(ctx, []storage.Claim{{DecisionID: d.ID, OrgID: d.OrgID, ClaimText: "claim"}}))
		_, err = testDB.CreateAssessment(ctx, d.OrgID, model.DecisionAssessment{
			DecisionID: d.ID, AssessorAgentID: "reviewer", Outcome: model.AssessmentCorrect,
		})
		require.NoError(t, err)
		switch kind {
		case "erase":
			erasedID = d.ID
			_, err = testDB.EraseDecision(ctx, d.OrgID, d.ID, "test", "admin", nil)
			require.NoError(t, err)
		case "hold":
			heldID = d.ID
		}
	}

	hold, err := testDB.CreateHold(ctx, storage.RetentionHold{
		OrgID: run.OrgID, AgentIDs: []string{agent}, Reason: "test",
		HoldFrom: now.Add(-time.Minute), HoldTo: now.Add(time.Minute), CreatedBy: "admin",
	})
	require.NoError(t, err)
	insertRetentionEvent(t, run, now)
	insertRetentionEvent(t, run, old)
	before := now.Add(time.Hour)
	preview, err := testDB.CountEligibleDecisions(ctx, run.OrgID, before, nil, &agent)
	require.NoError(t, err)
	want := storage.PurgeCount{Decisions: 2, Alternatives: 2, Evidence: 2, Claims: 2, Assessments: 2, Events: 1}
	require.Equal(t, want, preview)
	deleted, err := testDB.BatchDeleteDecisions(ctx, run.OrgID, before, nil, &agent, nil, 1)
	require.NoError(t, err)
	require.Equal(t, preview, deleted)
	require.Equal(t, map[string]any{
		"decisions": int64(2), "alternatives": int64(2), "evidence": int64(2),
		"claims": int64(2), "assessments": int64(2), "events": int64(1),
	}, deleted.Counts())

	_, err = testDB.GetDecision(ctx, run.OrgID, heldID, storage.GetDecisionOpts{})
	require.NoError(t, err)
	released, err := testDB.ReleaseHold(ctx, hold.ID, run.OrgID)
	require.NoError(t, err)
	require.True(t, released)
	preview, err = testDB.CountEligibleDecisions(ctx, run.OrgID, before, nil, &agent)
	require.NoError(t, err)
	require.Equal(t, storage.PurgeCount{Decisions: 1, Alternatives: 1, Evidence: 1, Claims: 1, Assessments: 1, Events: 1}, preview)
	deleted, err = testDB.BatchDeleteDecisions(ctx, run.OrgID, before, nil, &agent, nil, 1)
	require.NoError(t, err)
	require.Equal(t, preview, deleted)

	d, err := testDB.GetDecision(ctx, run.OrgID, erasedID, storage.GetDecisionOpts{})
	require.NoError(t, err)
	require.Equal(t, storage.ErasedSentinel, d.Outcome)
	proof, err := testDB.GetDecisionErasure(ctx, run.OrgID, erasedID)
	require.NoError(t, err)
	require.Equal(t, proof.ErasedHash, d.ContentHash)
	claims, err := testDB.FindClaimsByDecision(ctx, erasedID, run.OrgID)
	require.NoError(t, err)
	require.Len(t, claims, 1)
	require.Equal(t, storage.ErasedSentinel, claims[0].ClaimText)
	events, err := testDB.GetEventsByRun(ctx, run.OrgID, run.ID, 0)
	require.NoError(t, err)
	require.Len(t, events, 1)
	require.Equal(t, model.EventDecisionErased, events[0].EventType)
	deleted, err = testDB.BatchDeleteDecisions(ctx, run.OrgID, before, nil, &agent, nil, 1)
	require.NoError(t, err)
	require.Zero(t, deleted)
}

func TestRetentionTypeFiltersPreserveUnrelatedEvents(t *testing.T) {
	for _, mode := range []string{"manual", "policy"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			orgID := isolatedTestOrg(t)
			now := time.Now().UTC()
			newRun := func(kinds ...string) model.AgentRun {
				run, err := testDB.CreateRun(ctx, model.CreateRunRequest{OrgID: orgID, AgentID: "worker"})
				require.NoError(t, err)
				for _, kind := range kinds {
					d, err := testDB.CreateDecision(ctx, model.Decision{
						RunID: run.ID, OrgID: orgID, AgentID: run.AgentID, DecisionType: kind, Outcome: "test", Confidence: 0.9,
					})
					require.NoError(t, err)
					if kind == "erased" {
						_, err = testDB.EraseDecision(ctx, orgID, d.ID, "test", "admin", nil)
						require.NoError(t, err)
					}
				}
				insertRetentionEvent(t, run, now)
				return run
			}
			eligible := newRun("purge", "purge")
			mixed := newRun("purge", "keep")
			other := newRun("keep")
			unknown := newRun()
			erased := newRun("erased")

			before := now.Add(time.Hour)
			var decisionType *string
			var exclude []string
			want := storage.PurgeCount{Decisions: 3, Events: 1}
			if mode == "manual" {
				kind := "purge"
				decisionType = &kind
				preview, err := testDB.CountEligibleDecisions(ctx, orgID, before, decisionType, nil)
				require.NoError(t, err)
				require.Equal(t, want, preview)
			} else {
				exclude = []string{"keep"}
			}
			deleted, err := testDB.BatchDeleteDecisions(ctx, orgID, before, decisionType, nil, exclude, 1)
			require.NoError(t, err)
			require.Equal(t, want, deleted)
			for id, count := range map[uuid.UUID]int{eligible.ID: 0, mixed.ID: 1, other.ID: 1, unknown.ID: 1, erased.ID: 2} {
				events, err := testDB.GetEventsByRun(ctx, orgID, id, 0)
				require.NoError(t, err)
				require.Len(t, events, count)
			}
		})
	}
}

func insertRetentionEvent(t *testing.T, run model.AgentRun, at time.Time) {
	t.Helper()
	seq, err := testDB.ReserveSequenceNums(t.Context(), 1)
	require.NoError(t, err)
	require.NoError(t, testDB.InsertEvent(t.Context(), model.AgentEvent{
		ID: uuid.New(), RunID: run.ID, OrgID: run.OrgID, AgentID: run.AgentID,
		EventType: model.EventDecisionMade, SequenceNum: seq[0], Payload: map[string]any{},
		OccurredAt: at, CreatedAt: at,
	}))
}

func TestRetentionPartialFailureCountsCommittedBatches(t *testing.T) {
	ctx := t.Context()
	db := migrationPool(t, 1)
	agent := "partial-" + uuid.NewString()
	kind := "partial"
	now := time.Now().UTC()
	var blocked, first uuid.UUID
	for i := range 2 {
		run, err := db.CreateRun(ctx, model.CreateRunRequest{AgentID: agent})
		require.NoError(t, err)
		id := uuid.New()
		// Purge locks rows in UUID order. Force the second batch to fail
		// after deleting its event but before committing the decision delete.
		id[0] = byte(i)
		if i == 0 {
			first = id
		} else {
			blocked = id
		}
		_, err = db.CreateDecision(ctx, model.Decision{
			ID: id, RunID: run.ID, AgentID: agent, DecisionType: kind, Outcome: "test", Confidence: 0.7,
		})
		require.NoError(t, err)
		insertRetentionEvent(t, run, now)
	}

	// A leased search upsert must be replaced on the committed batch and
	// remain untouched on the rolled back one.
	_, err := db.Pool().Exec(ctx, `UPDATE search_outbox SET locked_until = now()+interval '1 hour'
		WHERE org_id = $1 AND decision_id IN ($2,$3) AND operation = 'upsert'`, uuid.Nil, first, blocked)
	require.NoError(t, err)

	// The test's private schema adds a foreign key without modifying the
	// migrated schema. Release it before retrying the same purge.
	_, err = db.Pool().Exec(ctx, `CREATE TABLE retention_blocker (id uuid REFERENCES public.decisions(id))`)
	require.NoError(t, err)
	_, err = db.Pool().Exec(ctx, `INSERT INTO retention_blocker VALUES ($1)`, blocked)
	require.NoError(t, err)
	before := now.Add(time.Hour)
	logID, err := db.StartDeletionLog(ctx, uuid.Nil, "manual", "admin", map[string]any{"before": before})
	require.NoError(t, err)
	counts, err := db.BatchDeleteDecisions(ctx, uuid.Nil, before, &kind, &agent, nil, 1)
	require.ErrorContains(t, err, "retention_blocker")
	require.Equal(t, storage.PurgeCount{Decisions: 1, Events: 1}, counts)
	_, err = db.GetDecision(ctx, uuid.Nil, first, storage.GetDecisionOpts{})
	require.ErrorIs(t, err, storage.ErrNotFound)
	remaining, err := db.CountEligibleDecisions(ctx, uuid.Nil, before, &kind, &agent)
	require.NoError(t, err)
	require.Equal(t, counts, remaining, "the failing transaction must roll back its event and decision")

	var pending, deferred, untouched int
	require.NoError(t, db.Pool().QueryRow(ctx, `
		SELECT count(*),
		       count(*) FILTER (WHERE decision_id=$2 AND operation='delete' AND locked_until IS NOT NULL),
		       count(*) FILTER (WHERE decision_id=$3 AND operation='upsert' AND locked_until IS NOT NULL)
		FROM search_outbox WHERE org_id=$1 AND decision_id IN ($2,$3)`, uuid.Nil, first, blocked).
		Scan(&pending, &deferred, &untouched))
	require.Equal(t, 2, pending)
	require.Equal(t, 1, deferred)
	require.Equal(t, 1, untouched)

	canceled, cancel := context.WithCancel(ctx)
	cancel()
	require.NoError(t, db.CompletePurgeLog(canceled, uuid.Nil, logID, counts, true))
	var recorded bool
	require.NoError(t, db.Pool().QueryRow(ctx, `
		SELECT completed_at IS NOT NULL AND deleted_counts @> '{"decisions":1,"events":1,"partial":true}'::jsonb
		FROM deletion_log WHERE id = $1 AND org_id = $2`, logID, uuid.Nil).Scan(&recorded))
	require.True(t, recorded)

	_, err = db.Pool().Exec(ctx, `DROP TABLE retention_blocker`)
	require.NoError(t, err)
	logID, err = db.StartDeletionLog(ctx, uuid.Nil, "manual", "admin", map[string]any{"before": before})
	require.NoError(t, err)
	counts, err = db.BatchDeleteDecisions(ctx, uuid.Nil, before, &kind, &agent, nil, 1)
	require.NoError(t, err)
	require.Equal(t, remaining, counts)
	require.NoError(t, db.CompletePurgeLog(ctx, uuid.Nil, logID, counts, false))
	require.NoError(t, db.Pool().QueryRow(ctx, `
		SELECT completed_at IS NOT NULL AND NOT (deleted_counts ? 'partial')
		FROM deletion_log WHERE id = $1 AND org_id = $2`, logID, uuid.Nil).Scan(&recorded))
	require.True(t, recorded)
}

// Hold the search outbox row so erasure is paused after scrubbing the
// decision but before publishing its proof. Start a purge against the previous
// snapshot, then release the blocker. Neither transaction should fail.
func TestRetentionRechecksConcurrentErasure(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	eraser, purger := migrationPool(t, 1), migrationPool(t, 1)
	agent := "erase-race-" + uuid.NewString()
	run, err := testDB.CreateRun(ctx, model.CreateRunRequest{AgentID: agent})
	require.NoError(t, err)
	d, err := testDB.CreateDecision(ctx, model.Decision{
		RunID: run.ID, AgentID: agent, DecisionType: "concurrent", Outcome: "test", Confidence: 0.8,
	})
	require.NoError(t, err)
	var erasePID, purgePID int
	require.NoError(t, eraser.Pool().QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&erasePID))
	require.NoError(t, purger.Pool().QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&purgePID))

	blocker, err := testDB.Pool().Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = blocker.Rollback(context.Background()) }()
	_, err = blocker.Exec(ctx, `SELECT id FROM search_outbox WHERE org_id=$1 AND decision_id=$2 FOR UPDATE`, d.OrgID, d.ID)
	require.NoError(t, err)
	waitForLock := func(pid int) {
		t.Helper()
		require.Eventually(t, func() bool {
			var waiting bool
			err := testDB.Pool().QueryRow(ctx, `SELECT cardinality(pg_blocking_pids($1)) > 0`, pid).Scan(&waiting)
			return err == nil && waiting
		}, 10*time.Second, 20*time.Millisecond)
	}
	erased := make(chan error, 1)
	go func() {
		_, err := eraser.EraseDecision(ctx, d.OrgID, d.ID, "test", "admin", nil)
		erased <- err
	}()
	waitForLock(erasePID)
	purged := make(chan error, 1)
	go func() {
		_, err := purger.BatchDeleteDecisions(ctx, d.OrgID, time.Now().Add(time.Hour), nil, &agent, nil, 1)
		purged <- err
	}()
	waitForLock(purgePID)
	require.NoError(t, blocker.Commit(ctx))
	require.NoError(t, <-erased)
	require.NoError(t, <-purged)
	proof, err := testDB.GetDecisionErasure(ctx, d.OrgID, d.ID)
	require.NoError(t, err)
	require.Equal(t, d.ContentHash, proof.OriginalHash)
}

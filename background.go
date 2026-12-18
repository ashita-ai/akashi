package akashi

import (
	"bytes"
	"context"
	"log/slog"
	"runtime/debug"
	"slices"
	"sort"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/ashita-ai/akashi/internal/conflicts"
	"github.com/ashita-ai/akashi/internal/model"
	"github.com/ashita-ai/akashi/internal/search"
	"github.com/ashita-ai/akashi/internal/server"
)

// runLoop runs fn on every tick of interval until ctx is cancelled.
// It recovers from panics in fn and logs them so a single bad tick
// cannot kill a background goroutine.
func (a *App) runLoop(ctx context.Context, name string, interval time.Duration, fn func(ctx context.Context)) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			a.safeRun(ctx, name, fn)
		}
	}
}

// safeRun executes fn with panic recovery. Extracted from runLoop so that a
// one-shot pass performed outside the ticker (such as the conflict backfill's
// startup sweep) carries the same protection a ticked pass does — otherwise a
// panic on the startup path takes the process down where the identical panic on
// the periodic path would only be logged.
func (a *App) safeRun(ctx context.Context, name string, fn func(ctx context.Context)) {
	defer func() {
		if r := recover(); r != nil {
			a.logger.Error("panic in background loop",
				"loop", name,
				"panic", r,
				"stack", string(debug.Stack()),
			)
		}
	}()
	fn(ctx)
}

// startupEmbeddingBackfill drains pending decision embeddings, outcome
// embeddings, and claims in bounded batches at startup, then sweeps periodically
// so an outage or API-key-rotation backlog drains to zero without blocking New().
func (a *App) startupEmbeddingBackfill(ctx context.Context) {
	a.safeRun(ctx, "embeddingBackfill", a.sweepEmbeddingBackfill)
	a.runLoop(ctx, "embeddingBackfill", 5*time.Minute, a.sweepEmbeddingBackfill)
}

func (a *App) sweepEmbeddingBackfill(ctx context.Context) {
	const (
		batchSize    = 100
		maxBatches   = 100
		batchTimeout = 2 * time.Minute
	)

	// Interleave main and outcome embedding backfills per batch so the newest
	// decisions receive BOTH vectors immediately (becoming conflict-scorable
	// right away) instead of waiting for the entire historical backlog of main
	// embeddings to finish before outcome embeddings begin.
	var totalEmb, totalOut int
	embDone, outDone := false, false
	for range maxBatches {
		if ctx.Err() != nil || (embDone && outDone) {
			break
		}
		if !embDone {
			bCtx, cancel := context.WithTimeout(ctx, batchTimeout)
			n, err := a.decisionSvc.BackfillEmbeddings(bCtx, batchSize)
			cancel()
			if err != nil {
				a.logger.Warn("embedding backfill failed", "error", err, "processed_so_far", totalEmb)
				embDone = true
			} else {
				totalEmb += n
				if n < batchSize {
					embDone = true
				}
			}
		}
		if ctx.Err() != nil {
			break
		}
		if !outDone {
			bCtx, cancel := context.WithTimeout(ctx, batchTimeout)
			n, err := a.decisionSvc.BackfillOutcomeEmbeddings(bCtx, batchSize)
			cancel()
			if err != nil {
				a.logger.Warn("outcome embedding backfill failed", "error", err, "processed_so_far", totalOut)
				outDone = true
			} else {
				totalOut += n
				if n < batchSize {
					outDone = true
				}
			}
		}
	}
	if totalEmb > 0 {
		a.logger.Info("embedding backfill complete", "count", totalEmb)
	}
	if totalOut > 0 {
		a.logger.Info("outcome embedding backfill complete", "count", totalOut)
	}

	var totalClaims int
	for range maxBatches {
		if ctx.Err() != nil {
			return
		}
		bCtx, cancel := context.WithTimeout(ctx, batchTimeout)
		n, err := a.decisionSvc.BackfillClaims(bCtx, batchSize)
		cancel()
		if err != nil {
			a.logger.Warn("claims backfill failed", "error", err, "processed_so_far", totalClaims)
			return
		}
		totalClaims += n
		if n < batchSize {
			break
		}
	}
	if totalClaims > 0 {
		a.logger.Info("claim extraction sweep finished", "decisions_completed", totalClaims)
	}
}

func (a *App) conflictBackfillLoop(ctx context.Context) {
	// Warm up the Ollama model before the backfill starts. Without this the
	// first backfill request pays the full cold-start cost (model load from
	// disk), which can exceed the per-call timeout on CPU hardware.
	if v, ok := a.conflictScorer.Validator().(*conflicts.OllamaValidator); ok {
		a.logger.Info("conflict backfill: warming up ollama model")
		if err := v.Warmup(ctx); err != nil {
			a.logger.Warn("conflict backfill: ollama warmup failed (will proceed anyway)", "error", err)
		} else {
			a.logger.Info("conflict backfill: ollama model ready")
		}
	}
	// Drain whatever is already pending, then keep sweeping. This ran exactly
	// once with a hardcoded batch of 500 until #745: the function was registered
	// alongside the genuine ticker loops and named like one, but scored a single
	// batch and returned. Any backlog larger than one batch — an operator-forced
	// rescore being the obvious case, which resets every decision's scored mark —
	// silently stopped at 500 and never resumed without a process restart.
	a.safeRun(ctx, "conflictBackfill", a.sweepConflictBackfill)
	a.runLoop(ctx, "conflictBackfill", a.cfg.ConflictBackfillInterval, a.sweepConflictBackfill)
}

// conflictBackfillMaxBatches bounds a single backfill sweep. BackfillScoring
// marks each decision scored as it goes, so the drain normally ends when a short
// batch comes back; this bound only matters if a decision is somehow never
// marked, which would otherwise re-fetch the same rows forever and spin the LLM
// judge hot. It is deliberately high enough that a real backlog drains in one
// sweep (200 * the default 500 = 100k decisions).
const conflictBackfillMaxBatches = 200

// sweepConflictBackfill drains the pending-scoring queue and reports what it did.
func (a *App) sweepConflictBackfill(ctx context.Context) {
	n := drainConflictBackfill(ctx, a.conflictScorer, a.cfg.ConflictBackfillBatchSize,
		conflictBackfillMaxBatches, a.logger)
	if n > 0 {
		a.logger.Info("conflict scoring backfill complete", "work_items_processed", n)
	}
}

// backfillScorer is the slice of the conflict scorer the drain needs, narrowed to
// an interface so the drain logic is testable without a database or an LLM.
type backfillScorer interface {
	BackfillScoring(ctx context.Context, batchSize int) (int, error)
}

// drainConflictBackfill scores pending decisions batch by batch until the queue
// is empty, returning the total number of decisions processed.
//
// Termination rests on BackfillScoring's contract: it processes at most
// batchSize decisions and marks each one scored, so a batch shorter than
// batchSize means nothing is left to score. TestBackfillScoring_MarksDecisionsScored
// pins that invariant — a second call over the same data returns 0.
//
// A batch error stops the sweep rather than retrying in place: the next tick
// retries from the same position, and continuing past an error risks hammering a
// failing database or judge. The error is logged with the count achieved so far
// so a partial sweep is never reported as a clean one.
func drainConflictBackfill(ctx context.Context, s backfillScorer, batchSize, maxBatches int, logger *slog.Logger) int {
	total := 0
	for range maxBatches {
		if ctx.Err() != nil {
			return total
		}
		n, err := s.BackfillScoring(ctx, batchSize)
		total += n
		if err != nil {
			logger.Warn("conflict scoring backfill failed",
				"error", err, "work_items_processed", total)
			return total
		}
		if n < batchSize {
			return total
		}
	}
	logger.Warn("conflict scoring backfill hit its per-sweep batch bound — remaining decisions wait for the next sweep",
		"max_batches", maxBatches, "batch_size", batchSize, "work_items_processed", total)
	return total
}

const maxConcurrentConflictHooks = 8

type conflictEventKey struct{}

// ConflictEventID returns the stable idempotency key for an OnConflictDetected
// callback, or uuid.Nil outside a callback. A reopening gets a new key.
func ConflictEventID(ctx context.Context) uuid.UUID {
	id, _ := ctx.Value(conflictEventKey{}).(uuid.UUID)
	return id
}

// Resume after the last organization served, even if it was deleted.
// ListOrganizationIDs returns a fresh UUID-ordered slice on every tick.
func resumeConflictHooks(ids []uuid.UUID, after *uuid.UUID) []uuid.UUID {
	if after == nil {
		return ids
	}
	i := sort.Search(len(ids), func(i int) bool { return bytes.Compare(ids[i][:], after[:]) > 0 })
	if i == 0 || i == len(ids) {
		return ids
	}
	return slices.Concat(ids[i:], ids[:i])
}

func (a *App) conflictRefreshLoop(ctx context.Context) {
	hookSem := make(chan struct{}, maxConcurrentConflictHooks)
	var hookWG sync.WaitGroup
	defer hookWG.Wait()

	// A slow materialized view refresh must not consume the notification
	// deadline. Keep one refresh in flight and wait for it on shutdown.
	hookWG.Go(func() {
		a.runLoop(ctx, "agentStateRefresh", a.cfg.ConflictRefreshInterval, func(ctx context.Context) {
			refresh, cancel := context.WithTimeout(ctx, conflictRefreshTimeout(a.cfg.ConflictRefreshInterval))
			defer cancel()
			if err := a.db.RefreshAgentState(refresh); err != nil {
				a.logger.Warn("agent state refresh failed", "error", err)
			}
		})
	})

	var after *uuid.UUID
	a.runLoop(ctx, "conflictRefresh", a.cfg.ConflictRefreshInterval, func(ctx context.Context) {
		opCtx, cancel := context.WithTimeout(ctx, conflictRefreshTimeout(a.cfg.ConflictRefreshInterval))
		defer cancel()

		if err := a.db.RefreshConflicts(opCtx); err != nil {
			a.logger.Warn("conflict refresh failed", "error", err)
			return
		}

		orgIDs, err := a.db.ListOrganizationIDs(opCtx)
		if err != nil {
			a.logger.Warn("conflict org list failed", "error", err)
			return
		}

		// One claim per organization per round. Only revisit organizations
		// that returned work. Each still gets at most 1,000 claims per tick.
		pending := resumeConflictHooks(orgIDs, after)
		for round := 0; round < 1000 && len(pending) > 0; round++ {
			next := pending[:0]
			for _, orgID := range pending {
				if opCtx.Err() != nil {
					return
				}
				if round == 0 {
					if err := a.db.PruneConflictNotifications(opCtx, orgID); err != nil {
						a.logger.Warn("conflict notification cleanup failed", "error", err, "org_id", orgID)
					}
					if len(a.decisionHooks) == 0 || opCtx.Err() != nil {
						after = &orgID
						continue
					}
				}
				select {
				case hookSem <- struct{}{}:
				case <-opCtx.Done():
					return
				}
				// Stop admitting work at the refresh deadline, but allow an
				// admitted claim time to commit even at the end of a short tick.
				if opCtx.Err() != nil {
					<-hookSem
					return
				}
				after = &orgID
				claimCtx, stopClaim := context.WithTimeout(ctx, 5*time.Second)
				eventID, c, err := a.db.ClaimConflictHook(claimCtx, orgID)
				stopClaim()
				if err != nil || c == nil {
					<-hookSem
					if err != nil {
						a.logger.Warn("conflict hook claim failed", "error", err, "org_id", orgID)
					}
					continue
				}
				next = append(next, orgID)
				hookWG.Go(func() {
					defer func() { <-hookSem }()
					a.deliverConflictHook(ctx, eventID, *c)
				})
			}
			pending = next
		}
	})
}

// Acknowledge only after every hook succeeds. A crash between a side effect
// and its acknowledgement retries with the same ConflictEventID.
func (a *App) deliverConflictHook(ctx context.Context, eventID uuid.UUID, c model.DecisionConflict) {
	hookCtx, cancel := context.WithTimeout(context.WithValue(ctx, conflictEventKey{}, eventID), 10*time.Second)
	defer cancel()
	ok := true
	for _, hook := range a.decisionHooks {
		if !a.invokeConflictHook(hookCtx, hook, c) {
			ok = false
		}
	}
	if ok {
		if err := a.db.CompleteConflictHook(hookCtx, c.OrgID, eventID); err != nil {
			a.logger.Warn("conflict hook acknowledgement failed", "error", err, "event_id", eventID)
		}
	}
}

// Recover per callback. A failing integration must leave the batch eligible
// for retry without starving hooks registered after it.
func (a *App) invokeConflictHook(ctx context.Context, hook server.DecisionHook, c model.DecisionConflict) bool {
	defer func() {
		if r := recover(); r != nil {
			a.logger.Error("panic in OnConflictDetected hook", "event_id", ConflictEventID(ctx), "panic", r, "stack", string(debug.Stack()))
		}
	}()
	if err := hook.OnConflictDetected(ctx, c); err != nil {
		a.logger.Warn("event hook OnConflictDetected failed", "error", err, "event_id", ConflictEventID(ctx))
		return false
	}
	return true
}

func (a *App) idempotencyCleanupLoop(ctx context.Context) {
	a.runLoop(ctx, "idempotencyCleanup", a.cfg.IdempotencyCleanupInterval, func(ctx context.Context) {
		opCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		deleted, err := a.db.CleanupIdempotencyKeys(opCtx, a.cfg.IdempotencyCompletedTTL, a.cfg.IdempotencyAbandonedTTL)
		if err != nil {
			a.logger.Warn("idempotency cleanup failed", "error", err)
			return
		}
		if deleted > 0 {
			a.logger.Info("idempotency cleanup deleted rows", "deleted", deleted)
		}
	})
}

func (a *App) hookCheckCleanupLoop(ctx context.Context) {
	a.runLoop(ctx, "hookCheckCleanup", 10*time.Minute, func(_ context.Context) {
		a.srv.Handlers().CleanupHookChecks()
	})
}

func (a *App) retentionLoop(ctx context.Context) {
	if a.cfg.RetentionInterval <= 0 {
		return
	}
	a.runLoop(ctx, "retention", a.cfg.RetentionInterval, func(ctx context.Context) {
		a.runRetention(ctx)
	})
}

func (a *App) claimEmbeddingRetryLoop(ctx context.Context) {
	if a.cfg.ClaimRetryInterval <= 0 {
		return
	}
	a.runLoop(ctx, "claimEmbeddingRetry", a.cfg.ClaimRetryInterval, func(ctx context.Context) {
		opCtx, cancel := context.WithTimeout(ctx, a.cfg.ClaimRetryInterval)
		defer cancel()
		n, err := a.decisionSvc.RetryFailedClaimEmbeddings(opCtx, 50, 3)
		if err != nil {
			a.logger.Warn("claim embedding retry failed", "error", err)
		} else if n > 0 {
			a.logger.Info("claim embedding retry complete", "retried", n)
		}
	})
}

// percentileRefreshLoop periodically recomputes signal percentile breakpoints for all orgs
// and stores them in the in-memory cache. ReScore uses these to normalize citation counts
// into distribution-aware [0,1] scores instead of using the hardcoded log saturation formula.
func (a *App) percentileRefreshLoop(ctx context.Context) {
	if a.cfg.PercentileRefreshInterval <= 0 {
		return
	}

	// Refresh immediately on startup to populate the cache before the first search.
	a.safeRun(ctx, "percentileRefresh", a.refreshPercentiles)
	a.runLoop(ctx, "percentileRefresh", a.cfg.PercentileRefreshInterval, a.refreshPercentiles)
}

func (a *App) refreshPercentiles(ctx context.Context) {
	opCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	orgIDs, err := a.db.ListOrganizationIDs(opCtx)
	if err != nil {
		a.logger.Warn("percentile refresh: list orgs", "error", err)
		return
	}

	refreshed := 0
	for _, orgID := range orgIDs {
		bp, err := a.db.GetCitationPercentilesForOrg(opCtx, orgID)
		if err != nil {
			a.logger.Warn("percentile refresh: org query failed", "org_id", orgID, "error", err)
			continue
		}
		a.percentileCache.Set(orgID, search.OrgPercentiles{
			CitationBreakpoints: bp,
			RefreshedAt:         time.Now(),
		})
		refreshed++
	}

	if refreshed > 0 {
		a.logger.Debug("percentile refresh complete", "orgs", refreshed)
	}
}

// autoResolveLoop periodically runs auto-resolution of conflicts based on org policies.
func (a *App) autoResolveLoop(ctx context.Context) {
	if a.cfg.AutoResolveInterval <= 0 {
		return
	}
	a.runLoop(ctx, "autoResolve", a.cfg.AutoResolveInterval, func(ctx context.Context) {
		if err := a.autoResolver.RunOnce(ctx); err != nil {
			a.logger.Warn("auto-resolve loop failed", "error", err)
		}
	})
}

// runRetention processes data retention policies for all orgs that have a
// retention_days set. Each org gets its own deletion_log entry. A global
// pass also prunes detector-inferred supersedes suggestions older than
// SupersedesSuggestionTTL — these are operational hints, not user data, and
// are pruned on a single global TTL regardless of per-org policy.
func (a *App) runRetention(ctx context.Context) {
	opCtx, cancel := context.WithTimeout(ctx, a.cfg.RetentionInterval/2)
	defer cancel()

	a.pruneStaleSupersedesSuggestions(opCtx)

	orgs, err := a.db.GetOrgsWithRetention(opCtx)
	if err != nil {
		a.logger.Warn("retention: failed to list orgs with policy", "error", err)
		return
	}
	if len(orgs) == 0 {
		return
	}

	for _, org := range orgs {
		cutoff := time.Now().UTC().AddDate(0, 0, -org.RetentionDays)
		criteria := map[string]any{"before": cutoff, "retention_days": org.RetentionDays}
		if len(org.RetentionExcludeTypes) > 0 {
			criteria["exclude_types"] = org.RetentionExcludeTypes
		}

		logID, err := a.db.StartDeletionLog(opCtx, org.OrgID, "policy", "", criteria)
		if err != nil {
			a.logger.Warn("retention: failed to start deletion log", "org_id", org.OrgID, "error", err)
			continue
		}

		counts, err := a.db.BatchDeleteDecisions(opCtx, org.OrgID, cutoff, nil, nil, org.RetentionExcludeTypes, 1000)
		if err != nil {
			a.logger.Warn("retention: batch delete failed", "org_id", org.OrgID, "error", err)
			// Still complete the log even on partial failure so the run is recorded.
		}

		if cerr := a.db.CompletePurgeLog(opCtx, org.OrgID, logID, counts, err != nil); cerr != nil {
			a.logger.Warn("retention: failed to complete deletion log", "org_id", org.OrgID, "error", cerr)
		}

		if counts.Decisions > 0 || counts.Events > 0 {
			a.logger.Info("retention: deleted stale records",
				"org_id", org.OrgID,
				"decisions", counts.Decisions,
				"events", counts.Events,
				"cutoff", cutoff,
			)
		}
	}
}

// pruneStaleSupersedesSuggestions removes detector-inferred supersedes
// suggestions that an agent never confirmed. Suggestions confirmed by a
// re-trace are retired by the migration-106 trigger at confirm time; this
// global TTL pass cleans up the long tail. Failures are warn-logged but do
// not abort the retention run — the next tick will retry.
func (a *App) pruneStaleSupersedesSuggestions(ctx context.Context) {
	if a.cfg.SupersedesSuggestionTTL <= 0 {
		return
	}
	cutoff := time.Now().UTC().Add(-a.cfg.SupersedesSuggestionTTL)
	n, err := a.db.DeleteOldSupersedesSuggestions(ctx, cutoff)
	if err != nil {
		a.logger.Warn("retention: prune supersedes suggestions failed", "error", err, "cutoff", cutoff)
		return
	}
	if n > 0 {
		a.logger.Info("retention: pruned stale supersedes suggestions", "count", n, "cutoff", cutoff)
	}
}

func contextWithOptionalTimeout(parent context.Context, timeout time.Duration) (context.Context, context.CancelFunc) {
	if timeout <= 0 {
		return context.WithCancel(parent)
	}
	return context.WithTimeout(parent, timeout)
}

func conflictRefreshTimeout(interval time.Duration) time.Duration {
	const max = 15 * time.Second
	if interval < max {
		return interval
	}
	return max
}

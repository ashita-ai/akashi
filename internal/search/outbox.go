//go:build !lite

package search

import (
	"context"
	"fmt"
	"log/slog"
	"runtime/debug"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/pgvector/pgvector-go"
	"go.opentelemetry.io/otel/metric"

	"github.com/ashita-ai/akashi/internal/telemetry"
)

// outboxEntry represents a single row from the search_outbox table.
type outboxEntry struct {
	ID         int64
	DecisionID uuid.UUID
	OrgID      uuid.UUID
	Operation  string
	Attempts   int
}

// DecisionForIndex holds the fields needed to build a Qdrant point.
// Populated by the outbox worker from Postgres.
type DecisionForIndex struct {
	ID                uuid.UUID
	OrgID             uuid.UUID
	AgentID           string
	DecisionType      string
	Confidence        float32
	CompletenessScore float32
	ValidFrom         time.Time
	ValidTo           *time.Time // non-nil when the decision has been superseded
	Embedding         []float32
	SessionID         *uuid.UUID
	AgentContext      map[string]any
	Project           *string // from generated column; handles all agent_context fallbacks
}

// OutboxWorker polls the search_outbox table and syncs changes to Qdrant.
type OutboxWorker struct {
	pool         *pgxpool.Pool
	index        *QdrantIndex
	logger       *slog.Logger
	pollInterval time.Duration
	batchSize    int

	started     atomic.Bool
	cancelLoop  context.CancelFunc
	done        chan struct{}
	once        sync.Once // guards close(done)
	drainOnce   sync.Once // guards Drain to prevent double-drain panics
	lastCleanup time.Time
	cleanupFn   func(context.Context) // test hook; nil uses w.cleanupDeadLetters
	drainCh     chan context.Context  // carries the drain context to pollLoop for the final poll
}

// NewOutboxWorker creates a new outbox worker.
func NewOutboxWorker(pool *pgxpool.Pool, index *QdrantIndex, logger *slog.Logger, pollInterval time.Duration, batchSize int) *OutboxWorker {
	return &OutboxWorker{
		pool:         pool,
		index:        index,
		logger:       logger,
		pollInterval: pollInterval,
		batchSize:    batchSize,
		done:         make(chan struct{}),
		drainCh:      make(chan context.Context, 1),
	}
}

// Start begins the background poll loop. It is safe to call only once;
// subsequent calls are no-ops and log a warning.
func (w *OutboxWorker) Start(ctx context.Context) {
	if !w.started.CompareAndSwap(false, true) {
		w.logger.Warn("search outbox: Start called more than once, ignoring")
		return
	}
	w.registerMetrics()
	loopCtx, cancel := context.WithCancel(ctx)
	w.cancelLoop = cancel
	go w.pollLoop(loopCtx)
}

// Drain signals the poll loop to stop, processes remaining entries, and blocks
// until done or the context expires. The ctx parameter is passed to the final
// poll so it respects the caller's deadline. Safe to call multiple times;
// only the first call triggers the drain.
func (w *OutboxWorker) Drain(ctx context.Context) {
	if !w.started.Load() {
		return
	}
	w.drainOnce.Do(func() {
		// Send the drain context to pollLoop via channel (race-free).
		// Must be sent before cancelLoop so pollLoop can receive it on ctx.Done().
		// Use a short timeout to avoid blocking if the channel is unexpectedly full.
		sendCtx, sendCancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		select {
		case w.drainCh <- ctx:
		case <-sendCtx.Done():
			w.logger.Warn("search outbox: drain context channel busy, final poll will use fallback timeout")
		}
		sendCancel()
		if w.cancelLoop != nil {
			w.cancelLoop()
		}
	})
	select {
	case <-w.done:
	case <-ctx.Done():
		w.logger.Warn("search outbox: drain timed out")
	}
}

func (w *OutboxWorker) pollLoop(ctx context.Context) {
	defer func() {
		if r := recover(); r != nil {
			w.logger.Error("search outbox: pollLoop panicked",
				"panic", r,
				"stack", string(debug.Stack()),
			)
		}
		w.once.Do(func() { close(w.done) })
	}()

	ticker := time.NewTicker(w.pollInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			// Final drain: prefer the drain context (sent by Drain via channel)
			// so the final poll respects the caller's deadline.
			var drainCtx context.Context
			select {
			case drainCtx = <-w.drainCh:
			default:
			}
			if drainCtx == nil {
				// Fallback for direct cancellation without Drain (e.g., tests).
				var cancel context.CancelFunc
				drainCtx, cancel = context.WithTimeout(context.Background(), 10*time.Second)
				defer cancel()
			}
			// Loop until no more pending entries or deadline exceeded (#67).
			// A single processBatch only handles batchSize rows; there may be more.
			w.drainOutbox(drainCtx)
			return
		case <-ticker.C:
			batchCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
			w.processBatch(batchCtx)
			cancel()
		}
	}
}

// drainOutbox processes batches in a loop until the outbox is empty or ctx expires.
func (w *OutboxWorker) drainOutbox(ctx context.Context) {
	for {
		if ctx.Err() != nil {
			w.logger.Warn("search outbox: drain deadline exceeded, remaining entries will sync on next startup")
			return
		}
		remaining := w.processBatchCount(ctx)
		if remaining == 0 {
			return
		}
		w.logger.Info("search outbox: drain batch processed", "processed", remaining)
	}
}

// maxOutboxAttempts must match the partial index predicate in migration 023
// (WHERE attempts < 10). Changing this value requires a new migration.
const maxOutboxAttempts = 10

// processBatch processes a single batch of outbox entries.
// Used by the ticker-driven poll loop.
func (w *OutboxWorker) processBatch(ctx context.Context) {
	w.processBatchCount(ctx)
}

// processBatchCount processes a single batch and returns the number of entries
// processed (0 when the outbox is empty or on error). Used by drainOutbox to
// know when to stop looping.
func (w *OutboxWorker) processBatchCount(ctx context.Context) int {
	if w.pool == nil {
		w.logger.Warn("search outbox: skipping batch, pool is nil")
		return 0
	}
	if w.index == nil {
		w.logger.Warn("search outbox: skipping batch, index is nil")
		return 0
	}

	tx, err := w.pool.Begin(ctx)
	if err != nil {
		w.logger.Error("search outbox: begin tx", "error", err)
		return 0
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// Select and lock pending entries.
	rows, err := tx.Query(ctx,
		`SELECT id, decision_id, org_id, operation, attempts
		 FROM search_outbox
		 WHERE (locked_until IS NULL OR locked_until < now())
		   AND attempts < $1
		 ORDER BY created_at ASC
		 LIMIT $2
		 FOR UPDATE SKIP LOCKED`,
		maxOutboxAttempts, w.batchSize,
	)
	if err != nil {
		w.logger.Error("search outbox: select pending", "error", err)
		return 0
	}

	entries, err := scanOutboxEntries(rows)
	if err != nil {
		w.logger.Error("search outbox: scan entries", "error", err)
		return 0
	}
	if len(entries) == 0 {
		// Release the read transaction before running periodic dead-letter
		// cleanup so an idle queue (or one containing only exhausted entries)
		// still archives and prunes old dead letters.
		_ = tx.Rollback(ctx)
		w.maybeCleanupDeadLetters(ctx)
		return 0
	}

	// Lock the entries for 60 seconds (must exceed the 30s batchCtx timeout
	// to prevent a second worker from picking up entries whose lock expired
	// while the first worker is still processing).
	entryIDs := make([]int64, len(entries))
	for i, e := range entries {
		entryIDs[i] = e.ID
	}
	if _, err := tx.Exec(ctx,
		`UPDATE search_outbox SET locked_until = now() + interval '60 seconds' WHERE id = ANY($1)`,
		entryIDs,
	); err != nil {
		w.logger.Error("search outbox: lock entries", "error", err)
		return 0
	}

	if err := tx.Commit(ctx); err != nil {
		w.logger.Error("search outbox: commit lock", "error", err)
		return 0
	}

	// Process upserts and deletes separately.
	var upserts []outboxEntry
	var deletes []outboxEntry
	for _, e := range entries {
		switch e.Operation {
		case "upsert":
			upserts = append(upserts, e)
		case "delete":
			deletes = append(deletes, e)
		}
	}

	if len(upserts) > 0 {
		w.processUpserts(ctx, upserts)
	}
	if len(deletes) > 0 {
		w.processDeletes(ctx, deletes)
	}

	// Periodically clean up dead-letter entries (attempts >= max, older than 7 days).
	w.maybeCleanupDeadLetters(ctx)

	return len(entries)
}

// maybeCleanupDeadLetters runs dead-letter archival at most once per hour.
func (w *OutboxWorker) maybeCleanupDeadLetters(ctx context.Context) {
	if time.Since(w.lastCleanup) <= time.Hour {
		return
	}
	if w.cleanupFn != nil {
		w.cleanupFn(ctx)
		w.lastCleanup = time.Now()
		return
	}
	if w.pool == nil {
		return
	}
	w.cleanupDeadLetters(ctx)
	w.lastCleanup = time.Now()
}

// cleanupDeadLetters archives exhausted outbox entries (attempts >= max, older
// than 7 days) into search_outbox_dead_letters and removes them from the main
// outbox table.
//
// Concurrency safety: FOR UPDATE SKIP LOCKED in the archive CTE ensures that
// concurrent OutboxWorker instances operating on different entries never
// conflict. The DELETE targets only the rows archived by this transaction
// (via RETURNING ids) to avoid cross-transaction contention (#75).
func (w *OutboxWorker) cleanupDeadLetters(ctx context.Context) {
	tx, err := w.pool.Begin(ctx)
	if err != nil {
		w.logger.Error("search outbox: begin dead-letter cleanup tx failed", "error", err)
		return
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// Archive candidates and capture their IDs in one statement.
	rows, err := tx.Query(ctx,
		`WITH candidates AS (
		    SELECT id, decision_id, org_id, operation, attempts, last_error, created_at, locked_until
		    FROM search_outbox
		    WHERE attempts >= $1
		      AND (locked_until IS NULL OR locked_until < now())
		      AND created_at < now() - interval '7 days'
		    FOR UPDATE SKIP LOCKED
		),
		archived AS (
		    INSERT INTO search_outbox_dead_letters (
		        outbox_id, decision_id, org_id, operation, attempts, last_error, created_at, locked_until
		    )
		    SELECT id, decision_id, org_id, operation, attempts, last_error, created_at, locked_until
		    FROM candidates
		    ON CONFLICT (outbox_id) DO NOTHING
		    RETURNING outbox_id
		)
		SELECT outbox_id FROM archived`,
		maxOutboxAttempts,
	)
	if err != nil {
		w.logger.Error("search outbox: archive dead-letters failed", "error", err)
		return
	}

	var archivedIDs []int64
	for rows.Next() {
		var id int64
		if scanErr := rows.Scan(&id); scanErr != nil {
			w.logger.Error("search outbox: scan archived id", "error", scanErr)
			rows.Close()
			return
		}
		archivedIDs = append(archivedIDs, id)
	}
	if err := rows.Err(); err != nil {
		w.logger.Error("search outbox: rows error after archive scan", "error", err)
		return
	}

	if len(archivedIDs) == 0 {
		return
	}

	// Delete only the rows we just archived — no re-query of the WHERE clause.
	tag, err := tx.Exec(ctx,
		`DELETE FROM search_outbox WHERE id = ANY($1)`,
		archivedIDs,
	)
	if err != nil {
		w.logger.Error("search outbox: delete archived dead-letters failed", "error", err)
		return
	}

	if err := tx.Commit(ctx); err != nil {
		w.logger.Error("search outbox: commit dead-letter cleanup failed", "error", err)
		return
	}

	if tag.RowsAffected() > 0 {
		w.logger.Info("search outbox: archived and cleaned dead-letter entries", "deleted", tag.RowsAffected())
	}
}

func (w *OutboxWorker) processUpserts(ctx context.Context, entries []outboxEntry) {
	// Fetch decision data from Postgres.
	decisionIDs := make([]uuid.UUID, len(entries))
	orgIDs := make([]uuid.UUID, len(entries))
	for i, e := range entries {
		decisionIDs[i] = e.DecisionID
		orgIDs[i] = e.OrgID
	}

	decisions, err := w.fetchDecisionsForIndex(ctx, decisionIDs, orgIDs)
	if err != nil {
		w.logger.Error("search outbox: fetch decisions", "error", err, "count", len(decisionIDs))
		w.failEntries(ctx, entries, err.Error())
		return
	}

	readyEntries, readyDecisions, pendingEntries, supersededEntries := partitionUpsertEntries(entries, decisions)

	if len(supersededEntries) > 0 {
		// Superseded decisions (valid_to IS NOT NULL) no longer belong in the
		// active vector index; delete their obsolete upsert outbox entries
		// immediately instead of deferring 10 times into dead letters.
		w.succeedEntries(ctx, supersededEntries)
		w.logger.Info("search outbox: skipped superseded upsert entries", "count", len(supersededEntries))
	}

	if len(readyEntries) > 0 {
		// Build Qdrant points from fetched decisions.
		points := make([]Point, 0, len(readyDecisions))
		for _, d := range readyDecisions {
			p := Point{
				ID:                d.ID,
				OrgID:             d.OrgID,
				AgentID:           d.AgentID,
				DecisionType:      d.DecisionType,
				Confidence:        d.Confidence,
				CompletenessScore: d.CompletenessScore,
				ValidFrom:         d.ValidFrom,
				Embedding:         d.Embedding,
				SessionID:         d.SessionID,
			}
			if d.AgentContext != nil {
				p.Tool = agentContextString(d.AgentContext, "server", "tool")
				p.Model = agentContextString(d.AgentContext, "client", "model")
			}
			if d.Project != nil {
				p.Project = *d.Project
			}
			points = append(points, p)
		}

		if err := w.index.Upsert(ctx, points); err != nil {
			w.logger.Error("search outbox: qdrant upsert", "error", err, "count", len(points))
			w.failEntries(ctx, readyEntries, err.Error())
		} else {
			w.succeedEntries(ctx, readyEntries)
			w.logger.Info("search outbox: upserted", "count", len(points))
		}
	}

	if len(pendingEntries) > 0 {
		// Entries with no current embedding (or whose decision row is not visible yet).
		// Defer with incrementing attempts so we eventually dead-letter if backfill never runs.
		// 30-minute backoff gives backfill time; after 10 cycles we surface for ops investigation.
		var toDefer, toFail []outboxEntry
		for _, e := range pendingEntries {
			if e.Attempts >= maxOutboxAttempts-1 {
				toFail = append(toFail, e)
			} else {
				toDefer = append(toDefer, e)
			}
		}
		if len(toFail) > 0 {
			w.failEntries(ctx, toFail, "decision not ready after max defer cycles (missing embedding or not found)")
		}
		if len(toDefer) > 0 {
			w.deferPendingEntries(ctx, toDefer, "decision not ready for indexing (missing embedding or not found)")
		}
	}
}

func (w *OutboxWorker) processDeletes(ctx context.Context, entries []outboxEntry) {
	// Undo may restore a decision between leasing and sending the delete.
	// Check both the original work ID and the current decision state. Missing
	// decisions and GDPR tombstones must still be removed from the index.
	keys := make([]int64, len(entries))
	orgs := make([]uuid.UUID, len(entries))
	for i, e := range entries {
		keys[i], orgs[i] = e.ID, e.OrgID
	}
	rows, err := w.pool.Query(ctx, `
		SELECT o.id FROM search_outbox o
		JOIN unnest($1::bigint[], $2::uuid[]) AS work(id,org_id)
			ON work.id=o.id AND work.org_id=o.org_id
		WHERE o.operation='delete' AND NOT EXISTS (
			SELECT 1 FROM decisions d
			WHERE d.org_id=o.org_id AND d.id=o.decision_id AND d.valid_to IS NULL
			AND NOT EXISTS(SELECT 1 FROM decision_erasures e WHERE e.org_id=d.org_id AND e.decision_id=d.id)
		)`, keys, orgs)
	if err != nil {
		w.failEntries(ctx, entries, err.Error())
		return
	}
	active, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil {
		w.failEntries(ctx, entries, err.Error())
		return
	}
	wanted := make(map[int64]bool, len(active))
	for _, id := range active {
		wanted[id] = true
	}
	var ids []uuid.UUID
	var pending, obsolete []outboxEntry
	for _, e := range entries {
		if wanted[e.ID] {
			pending = append(pending, e)
			ids = append(ids, e.DecisionID)
		} else {
			obsolete = append(obsolete, e)
		}
	}
	if len(obsolete) > 0 {
		w.succeedEntries(ctx, obsolete)
	}
	if len(pending) == 0 {
		return
	}
	entries = pending

	if err := w.index.DeleteByIDs(ctx, ids); err != nil {
		w.logger.Error("search outbox: qdrant delete", "error", err, "count", len(ids))
		w.failEntries(ctx, entries, err.Error())
		return
	}

	w.succeedEntries(ctx, entries)
	w.logger.Info("search outbox: deleted", "count", len(ids))
}

func (w *OutboxWorker) succeedEntries(ctx context.Context, entries []outboxEntry) {
	ids := make([]int64, len(entries))
	for i, e := range entries {
		ids[i] = e.ID
	}
	if _, err := w.pool.Exec(ctx,
		`DELETE FROM search_outbox WHERE id = ANY($1)`, ids,
	); err != nil {
		w.logger.Error("search outbox: delete completed entries", "error", err)
	}
}

// deferPendingEntries defers entries, incrementing attempts and using a 30-minute
// backoff. Entries that exceed maxOutboxAttempts are routed to failEntries instead.
// This prevents infinite defer loops when backfill never runs (e.g. noop embedder).
func (w *OutboxWorker) deferPendingEntries(ctx context.Context, entries []outboxEntry, errMsg string) {
	ids := make([]int64, len(entries))
	for i, e := range entries {
		ids[i] = e.ID
	}
	if _, err := w.pool.Exec(ctx,
		`UPDATE search_outbox
		 SET attempts = attempts + 1,
		     last_error = $1,
		     locked_until = now() + interval '30 minutes'
		 WHERE id = ANY($2)`,
		errMsg, ids,
	); err != nil {
		w.logger.Error("search outbox: defer pending entries", "error", err)
	}
}

func (w *OutboxWorker) failEntries(ctx context.Context, entries []outboxEntry, errMsg string) {
	ids := make([]int64, len(entries))
	for i, e := range entries {
		ids[i] = e.ID
	}
	// Exponential backoff: locked_until = now() + 2^attempts seconds (capped at 5 minutes).
	// Each entry in the batch has the same attempt count (incremented atomically), so
	// the backoff is uniform per batch. This prevents tight retry loops during Qdrant outages.
	if _, err := w.pool.Exec(ctx,
		`UPDATE search_outbox
		 SET attempts = attempts + 1,
		     last_error = $1,
		     locked_until = now() + LEAST(POWER(2, attempts + 1), 300) * interval '1 second'
		 WHERE id = ANY($2)`,
		errMsg, ids,
	); err != nil {
		w.logger.Error("search outbox: update failed entries", "error", err)
	}

	// Log dead-letter entries (attempts >= maxOutboxAttempts after increment).
	for _, e := range entries {
		if e.Attempts+1 >= maxOutboxAttempts {
			w.logger.Warn("search outbox: dead-letter entry",
				"outbox_id", e.ID,
				"decision_id", e.DecisionID,
				"operation", e.Operation,
				"attempts", e.Attempts+1,
			)
		}
	}
}

func (w *OutboxWorker) fetchDecisionsForIndex(ctx context.Context, ids, orgIDs []uuid.UUID) ([]DecisionForIndex, error) {
	if len(ids) == 0 || len(orgIDs) == 0 || len(ids) != len(orgIDs) {
		return nil, nil
	}

	// Fetch decisions regardless of embedding status or valid_to so that:
	//   - not-yet-embedded active decisions are deferred for backfill (#60),
	//   - superseded decisions (valid_to IS NOT NULL) are distinguished from
	//     missing rows and have their obsolete upsert entries completed
	//     immediately rather than deferring into dead letters.
	// Scoped strictly by (id, org_id) for multi-tenancy isolation.
	rows, err := w.pool.Query(ctx,
		`SELECT d.id, d.org_id, d.agent_id, d.decision_type, d.confidence, d.completeness_score, d.valid_from, d.valid_to, d.embedding,
		        d.session_id, d.agent_context, d.project
		 FROM decisions d
		 JOIN unnest($1::uuid[], $2::uuid[]) AS pair(did, oid)
		   ON d.id = pair.did AND d.org_id = pair.oid`,
		ids, orgIDs,
	)
	if err != nil {
		return nil, fmt.Errorf("search outbox: query decisions: %w", err)
	}
	defer rows.Close()

	var results []DecisionForIndex
	for rows.Next() {
		var d DecisionForIndex
		var emb *pgvector.Vector
		if err := rows.Scan(
			&d.ID, &d.OrgID, &d.AgentID, &d.DecisionType,
			&d.Confidence, &d.CompletenessScore, &d.ValidFrom, &d.ValidTo, &emb,
			&d.SessionID, &d.AgentContext, &d.Project,
		); err != nil {
			return nil, fmt.Errorf("search outbox: scan decision: %w", err)
		}
		if emb != nil {
			d.Embedding = emb.Slice()
		}
		results = append(results, d)
	}
	return results, rows.Err()
}

// registerMetrics registers observable OTEL gauges for outbox health monitoring.
func (w *OutboxWorker) registerMetrics() {
	meter := telemetry.Meter("akashi/outbox")

	_, _ = meter.Int64ObservableGauge("akashi.outbox.depth",
		metric.WithDescription("Estimated pending entries in the search outbox (via pg_class.reltuples)"),
		metric.WithInt64Callback(func(ctx context.Context, o metric.Int64Observer) error {
			if w.pool == nil {
				return nil
			}
			// Use pg_class.reltuples for an O(1) estimate instead of SELECT COUNT(*),
			// which requires a full table scan and becomes expensive under sustained
			// Qdrant outages when the outbox table grows.
			var estimate float64
			err := w.pool.QueryRow(ctx,
				`SELECT reltuples FROM pg_class WHERE relname = 'search_outbox'`,
			).Scan(&estimate)
			if err != nil {
				return nil // Non-fatal: just skip this observation.
			}
			// reltuples can be -1 before the first VACUUM/ANALYZE; treat as zero.
			if estimate < 0 {
				estimate = 0
			}
			o.Observe(int64(estimate))
			return nil
		}),
	)
}

func scanOutboxEntries(rows pgx.Rows) ([]outboxEntry, error) {
	defer rows.Close()
	var entries []outboxEntry
	for rows.Next() {
		var e outboxEntry
		if err := rows.Scan(&e.ID, &e.DecisionID, &e.OrgID, &e.Operation, &e.Attempts); err != nil {
			return nil, fmt.Errorf("search outbox: scan entry: %w", err)
		}
		entries = append(entries, e)
	}
	return entries, rows.Err()
}

// agentContextString extracts a string value from agent_context, checking the
// namespaced path first (PR #180: server/client sub-objects) then falling back
// to the legacy flat path (pre-PR #180 decisions).
func agentContextString(ctx map[string]any, namespace, key string) string {
	if ns, ok := ctx[namespace].(map[string]any); ok {
		if v, ok := ns[key].(string); ok {
			return v
		}
	}
	if v, ok := ctx[key].(string); ok {
		return v
	}
	return ""
}

// partitionUpsertEntries splits outbox entries by the state of the backing decision row.
// Returns:
//   - readyEntries: outbox rows that have an active decision with embedding
//   - readyDecisions: decisions in the same order as readyEntries
//   - pendingEntries: outbox rows whose decision is not yet visible or lacks an embedding
//   - supersededEntries: outbox rows whose decision has valid_to IS NOT NULL (obsolete upsert)
func partitionUpsertEntries(entries []outboxEntry, decisions []DecisionForIndex) (
	readyEntries []outboxEntry,
	readyDecisions []DecisionForIndex,
	pendingEntries []outboxEntry,
	supersededEntries []outboxEntry,
) {
	byID := make(map[uuid.UUID]DecisionForIndex, len(decisions))
	for _, d := range decisions {
		byID[d.ID] = d
	}

	readyEntries = make([]outboxEntry, 0, len(entries))
	readyDecisions = make([]DecisionForIndex, 0, len(entries))
	pendingEntries = make([]outboxEntry, 0)
	supersededEntries = make([]outboxEntry, 0)
	for _, e := range entries {
		d, ok := byID[e.DecisionID]
		if !ok {
			// Decision not found (possibly not yet visible). Defer for later retry.
			pendingEntries = append(pendingEntries, e)
			continue
		}
		if d.ValidTo != nil {
			// Decision has already been superseded; obsolete upsert should be
			// completed/deleted immediately instead of deferring into dead letters.
			supersededEntries = append(supersededEntries, e)
			continue
		}
		if d.Embedding == nil {
			// Active decision lacks an embedding (noop embedder, transient failure).
			// Defer for later retry.
			pendingEntries = append(pendingEntries, e)
			continue
		}
		readyEntries = append(readyEntries, e)
		readyDecisions = append(readyDecisions, d)
	}
	return readyEntries, readyDecisions, pendingEntries, supersededEntries
}

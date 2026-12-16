package decisions

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/pgvector/pgvector-go"

	"github.com/ashita-ai/akashi/internal/authz"
	"github.com/ashita-ai/akashi/internal/model"
	"github.com/ashita-ai/akashi/internal/search"
	"github.com/ashita-ai/akashi/internal/storage"
)

// CheckInput holds the parameters for a precedent check.
type CheckInput struct {
	// Granted limits the search before ranking. Nil is unrestricted.
	Granted      map[string]bool
	DecisionType string
	Query        string
	AgentID      string
	Project      string
	Limit        int
}

// A slash can separate setting components as well as directories. Try
// declarations first, then file or task references. Apply grants and
// the project filter before counting or limiting.
func (input CheckInput) exactLookups(filters model.QueryFilters) []model.QueryRequest {
	if input.Project == "" || input.Project == "*" {
		return nil
	}
	var requests []model.QueryRequest
	if key := model.BindingSearchKey(input.Query); key != "" {
		requests = append(requests, model.QueryRequest{Filters: filters, Limit: input.Limit, DeclaredBindingKey: key})
	}
	if name := repositoryPath(input.Query); name != "" {
		requests = append(requests, model.QueryRequest{Filters: filters, Limit: input.Limit, EvidencePath: name})
	}
	if ref := strings.TrimSpace(input.Query); taskReference.MatchString(ref) {
		requests = append(requests, model.QueryRequest{Filters: filters, Limit: input.Limit, TaskReference: ref})
	}
	return requests
}

// Check performs a precedent lookup by semantic search or structured query.
func (s *Service) Check(ctx context.Context, orgID uuid.UUID, input CheckInput) (model.CheckResponse, error) {
	if input.Limit <= 0 {
		input.Limit = 5
	}

	// Build the shared filter set (applied on both search and structured query paths).
	// DecisionType is optional — omitting it broadens the search across all types.
	filters := model.QueryFilters{}
	if input.DecisionType != "" {
		dt := input.DecisionType
		filters.DecisionType = &dt
	}
	if input.AgentID != "" {
		filters.AgentIDs = []string{input.AgentID}
	}
	if input.Project != "" {
		filters.Project = &input.Project
	}

	if !authz.ScopeAgents(&filters, input.Granted) {
		return model.CheckResponse{Decisions: []model.Decision{}}, nil
	}

	// Run the three independent lookups concurrently.
	var (
		decisions         []model.Decision
		searchErr         error
		partial           bool
		fileMatch         bool
		taskMatch         bool
		bindingKey        string
		bindingIncomplete bool
		conflicts         []model.DecisionConflict
		conflictErr       error
		resolutions       []model.ConflictResolution
	)
	var wg sync.WaitGroup

	// 1. Search or structured query.
	wg.Add(1)
	go func() {
		defer wg.Done()
		if input.Query != "" {
			for _, req := range input.exactLookups(filters) {
				rows, total, err := s.db.QueryDecisions(ctx, orgID, req)
				if err != nil {
					searchErr = fmt.Errorf("check: exact reference: %w", err)
					return
				}
				if len(rows) > 0 {
					decisions = rows
					bindingKey = req.DeclaredBindingKey
					bindingIncomplete = bindingKey != "" && total > len(rows)
					fileMatch = req.EvidencePath != ""
					taskMatch = req.TaskReference != ""
					partial = fileMatch || taskMatch
					return
				}
			}
			// A newer .bak mention can crowd the actual file out of a
			// short page. Filter a bounded candidate set before trimming.
			limit := input.Limit
			isReference := repositoryPath(input.Query) != "" || taskReference.MatchString(strings.TrimSpace(input.Query))
			if isReference {
				limit = max(limit, 20)
			}
			decisions, partial, searchErr = s.checkQueryMatches(ctx, orgID, input.Query, filters, limit, input.Granted)
			if isReference && len(decisions) > 0 {
				decisions = referenceFallback(input.Query, decisions)
				decisions = decisions[:min(input.Limit, len(decisions))]
				partial = len(decisions) > 0
			}
		} else {
			queried, _, err := s.db.QueryDecisions(ctx, orgID, model.QueryRequest{
				Filters:  filters,
				Include:  []string{"alternatives"},
				OrderBy:  "valid_from",
				OrderDir: "desc",
				Limit:    input.Limit,
			})
			if err != nil {
				searchErr = fmt.Errorf("check: query: %w", err)
				return
			}
			decisions = queried
		}
	}()

	// 2. List open conflicts. When input.Query == "", we fetch project/type-scoped
	// open conflicts concurrently. When input.Query != "", we scope conflicts to
	// the returned decisions after lookup #1 finishes so unrelated project conflicts
	// do not pollute query-scoped checks and trigger false action_needed flags.
	if input.Query == "" {
		wg.Add(1)
		go func() {
			defer wg.Done()
			listed, err := s.listCheckConflicts(ctx, orgID, nil, input)
			if err != nil {
				conflictErr = err
				s.logger.Warn("check: list conflicts", "error", err)
				return
			}
			conflicts = listed
		}()
	}

	// A typed browse can load history concurrently. For a text search,
	// scope both sides of each resolution to the caller and require a
	// matched decision before applying the limit.
	var resolutionsUnavailable bool
	loadResolutions := func(ids []uuid.UUID) {
		res, err := s.db.ListCheckResolutions(ctx, orgID, storage.ResolutionScope{
			DecisionType: input.DecisionType, Project: input.Project, AgentID: input.AgentID,
			Granted: input.Granted, DecisionIDs: ids,
		}, input.Limit)
		if err != nil {
			resolutionsUnavailable = true
			s.logger.Warn("check: get prior resolutions", "error", err)
			return
		}
		resolutions = res
	}
	if input.DecisionType != "" && input.Query == "" {
		wg.Go(func() { loadResolutions(nil) })
	}
	wg.Wait()

	if searchErr != nil {
		return model.CheckResponse{}, searchErr
	}

	// 2b. For query-scoped checks, fetch only open conflicts involving the
	// decisions matched by the query.
	if input.Query != "" && len(decisions) > 0 {
		listed, err := s.listCheckConflicts(ctx, orgID, decisions, input)
		if err != nil {
			conflictErr = err
			s.logger.Warn("check: list query-scoped conflicts", "error", err)
		} else {
			conflicts = listed
		}
	}

	if input.Query != "" && input.DecisionType != "" && len(decisions) > 0 && !partial {
		ids := make([]uuid.UUID, len(decisions))
		for i := range decisions {
			ids[i] = decisions[i].ID
		}
		loadResolutions(ids)
	}

	// 4. Fetch detector-inferred supersedes suggestions for the returned
	// decisions. Sequential after wg.Wait because the input set is the IDs
	// from lookup #1. A failure leaves search intact but disables citation hints.
	var suggestionsUnavailable bool
	var suggestions []model.SupersedesSuggestion
	if len(decisions) > 0 {
		got, err := s.currentSupersedesSuggestions(ctx, orgID, decisions)
		if err != nil {
			suggestionsUnavailable = true
			s.logger.Warn("check: list supersedes suggestions", "error", err)
		} else {
			suggestions = got
		}
	}

	// Full responses promise an array, including for a search with no hits.
	if decisions == nil {
		decisions = []model.Decision{}
	}
	resp := model.CheckResponse{
		HasPrecedent:                len(decisions) > 0,
		PartialMatch:                partial,
		EvidencePathMatch:           fileMatch,
		TaskReferenceMatch:          taskMatch,
		DeclaredBindingKey:          bindingKey,
		BindingMatchesIncomplete:    bindingIncomplete,
		BrowseOnly:                  strings.TrimSpace(input.Query) == "",
		Decisions:                   decisions,
		Conflicts:                   conflicts,
		ConflictsUnavailable:        conflictErr != nil || resolutionsUnavailable,
		PriorResolutions:            resolutions,
		SupersedesSuggestions:       suggestions,
		PrecedentSignalsUnavailable: suggestionsUnavailable,
	}

	return resp, nil
}

func (s *Service) checkQueryMatches(ctx context.Context, orgID uuid.UUID, query string, filters model.QueryFilters, limit int, granted map[string]bool) ([]model.Decision, bool, error) {
	terms := taskTerms(query)
	filters.FullTextOnly = len(terms) > 0
	results, err := s.SearchScoped(ctx, orgID, query, true, filters, limit, granted)
	if err != nil {
		return nil, false, fmt.Errorf("check: search: %w", err)
	}
	var matches []model.Decision
	var loose bool
	for _, sr := range results {
		// Full-text ranks can be near zero even for literal matches.
		if sr.FullTextMatch || (sr.SimilarityScore >= 0.3 && (sr.QdrantRank > 0 || !filters.FullTextOnly)) {
			// SQLite LIKE matches a complete literal, including dotted keys.
			// PostgreSQL's multi-word ILIKE fallback can match just one term.
			loose = loose || (!sr.FullTextMatch && sr.QdrantRank == 0 && len(strings.Fields(query)) > 1)
			matches = append(matches, sr.Decision)
		}
	}

	// Search returns either vector or text results. Even a perfect vector
	// match can fall below the cutoff after recency weighting. Retry once
	// only for rejected vector results, keeping loose substring hits out.
	if len(matches) == 0 && len(results) > 0 && results[0].QdrantRank > 0 {
		text, err := s.db.SearchDecisionsByText(ctx, orgID, query, filters, limit)
		if err != nil {
			return nil, false, fmt.Errorf("check: search: full-text retry: %w", err)
		}
		for _, sr := range text {
			if sr.FullTextMatch {
				matches = append(matches, sr.Decision)
			}
		}
	}
	if len(matches) > 0 || len(terms) == 0 {
		return matches, loose, nil
	}
	// One bounded lexical lookup, never another embedding or agent call.
	candidates, err := s.db.SearchDecisionsByText(ctx, orgID, strings.Join(terms, " OR "), filters, 20)
	if err != nil {
		return nil, false, fmt.Errorf("check: task search: %w", err)
	}
	matches = taskMatches(candidates, terms, limit)
	return matches, len(matches) > 0, nil
}

// A stored suggestion can outlive its predecessor when another agent
// supersedes it. Check both sides in one current-state read, even for callers
// with unrestricted grants. Confirmation rechecks them in its transaction.
func (s *Service) currentSupersedesSuggestions(ctx context.Context, orgID uuid.UUID, decisions []model.Decision) ([]model.SupersedesSuggestion, error) {
	ids := make([]uuid.UUID, len(decisions))
	for i := range decisions {
		ids[i] = decisions[i].ID
	}
	hints, err := s.db.ListSupersedesSuggestionsForCheck(ctx, orgID, ids)
	if err != nil || len(hints) == 0 {
		return nil, err
	}

	referenced := make(map[uuid.UUID]struct{}, len(hints))
	for _, hint := range hints {
		referenced[hint.SupersedingID] = struct{}{}
		referenced[hint.SupersededID] = struct{}{}
	}
	current, err := s.db.GetDecisionsByIDs(ctx, orgID, slices.Collect(maps.Keys(referenced)))
	if err != nil {
		return nil, fmt.Errorf("check current decisions for supersedes suggestions: %w", err)
	}
	matched := make(map[uuid.UUID]*model.Decision, len(decisions))
	for i := range decisions {
		matched[decisions[i].ID] = &decisions[i]
	}
	var out []model.SupersedesSuggestion
	for _, hint := range hints {
		replacement, hasReplacement := current[hint.SupersedingID]
		predecessor, hasPredecessor := current[hint.SupersededID]
		if !hasReplacement || !hasPredecessor {
			continue
		}
		// Erasure between the two queries scrubs content without setting valid_to.
		if replacement.Outcome == storage.ErasedSentinel || predecessor.Outcome == storage.ErasedSentinel {
			continue
		}
		// Project assignments can change after the suggestion query. Recheck
		// cited replacements on the same rows used for the displayed outcomes.
		if hint.SuggestedBy == storage.CitedReplacementSource && !sameCitedProject(replacement.Project, predecessor.Project) {
			continue
		}
		// Mark both matched sides before grant filtering. Only outgoing
		// suggestions may carry details into the response.
		if d := matched[hint.SupersededID]; d != nil {
			d.PendingReplacement = true
		}
		d := matched[hint.SupersedingID]
		if d == nil {
			continue
		}
		d.PendingReplacement = true
		hint.SupersedingOutcome = replacement.Outcome
		hint.SupersededOutcome = predecessor.Outcome
		out = append(out, hint)
	}
	return out, nil
}

// listCheckConflicts submits the full scope in one read. Limiting a broader
// result first could lose the only visible pair on either side of a match.
func (s *Service) listCheckConflicts(ctx context.Context, orgID uuid.UUID, matches []model.Decision, input CheckInput) ([]model.DecisionConflict, error) {
	f := storage.ConflictFilters{Granted: input.Granted, StatusIn: []string{"open"}}
	if input.AgentID != "" {
		f.AgentID = &input.AgentID
	}
	if input.DecisionType != "" {
		f.DecisionType = &input.DecisionType
	}
	if input.Project != "" {
		f.Project = &input.Project
	}
	if input.Query != "" {
		for _, d := range matches {
			if d.ID != uuid.Nil {
				f.DecisionIDs = append(f.DecisionIDs, d.ID)
			}
		}
		if len(f.DecisionIDs) == 0 {
			return nil, nil
		}
	}
	return s.db.ListConflicts(ctx, orgID, f, input.Limit, 0)
}

// Search performs semantic or text-based search over decisions.
// Fallback chain: Qdrant (semantic) → ILIKE text search (keyword).
// When semantic is true and Qdrant is healthy, it queries Qdrant and hydrates
// results from Postgres. On any Qdrant failure or empty result set, it falls
// through to text search.
func (s *Service) Search(ctx context.Context, orgID uuid.UUID, query string, semantic bool, filters model.QueryFilters, limit int) ([]model.SearchResult, error) {
	return s.SearchScoped(ctx, orgID, query, semantic, filters, limit, nil)
}

// SearchScoped restricts both the index lookup and the signals used to rank
// hydrated rows. A stale index must not grant access to a different owner.
func (s *Service) SearchScoped(ctx context.Context, orgID uuid.UUID, query string, semantic bool, filters model.QueryFilters, limit int, granted map[string]bool) ([]model.SearchResult, error) {
	if !authz.ScopeAgents(&filters, granted) {
		return []model.SearchResult{}, nil
	}
	if semantic && s.searcher != nil && !s.isNoopEmbedder() {
		if err := s.searcher.Healthy(ctx); err == nil {
			embStart := time.Now()
			queryEmb, err := s.embedder.Embed(ctx, query)
			if err != nil {
				s.logger.Warn("search: embedding failed, falling back to text", "error", err)
			} else if !isZeroVector(queryEmb) {
				s.embeddingDuration.Record(ctx, float64(time.Since(embStart).Milliseconds()))
				searchStart := time.Now()
				results, err := s.searcher.Search(ctx, orgID, queryEmb.Slice(), filters, limit)
				s.searchDuration.Record(ctx, float64(time.Since(searchStart).Milliseconds()))
				switch {
				case err != nil:
					s.logger.Warn("search: qdrant query failed, falling back to text", "error", err)
				case len(results) > 0:
					hydrated, err := s.hydrateAndReScore(ctx, orgID, results, filters, limit, granted)
					if err != nil || len(hydrated) > 0 {
						return hydrated, err
					}
					// An asynchronous index can return only superseded decisions.
					s.logger.Debug("search: no active vector matches, falling back to text")
				default:
					s.logger.Debug("search: qdrant returned no results, falling back to text")
				}
			}
		} else {
			s.logger.Debug("search: qdrant unhealthy, using text search", "error", err)
		}
	}

	return s.db.SearchDecisionsByText(ctx, orgID, query, filters, limit)
}

// matchesSearchFilters mirrors structured search on the authoritative row.
// SearchScoped already narrowed AgentIDs to the caller's grants.
func matchesSearchFilters(d model.Decision, f model.QueryFilters) bool {
	if tr := f.TimeRange; tr != nil {
		if tr.From != nil && d.ValidFrom.Before(*tr.From) || tr.To != nil && d.ValidFrom.After(*tr.To) {
			return false
		}
	}
	return (len(f.AgentIDs) == 0 || slices.Contains(f.AgentIDs, d.AgentID)) &&
		(f.RunID == nil || d.RunID == *f.RunID) &&
		(f.DecisionType == nil || d.DecisionType == *f.DecisionType) &&
		(f.ConfidenceMin == nil || d.Confidence >= *f.ConfidenceMin) &&
		(f.Outcome == nil || d.Outcome == *f.Outcome) &&
		(f.SessionID == nil || d.SessionID != nil && *d.SessionID == *f.SessionID) &&
		(f.Tool == nil || d.Tool != nil && *d.Tool == *f.Tool) &&
		(f.Model == nil || d.Model != nil && *d.Model == *f.Model) &&
		(f.Project == nil || d.Project != nil && *d.Project == *f.Project)
}

// hydrateAndReScore fetches full decisions from Postgres, enriches them with outcome signals,
// and applies completeness+outcome+recency re-scoring (spec 36).
func (s *Service) hydrateAndReScore(ctx context.Context, orgID uuid.UUID, results []search.Result, filters model.QueryFilters, limit int, granted map[string]bool) ([]model.SearchResult, error) {
	if len(results) == 0 {
		return []model.SearchResult{}, nil
	}

	ids := make([]uuid.UUID, len(results))
	for i, r := range results {
		ids[i] = r.DecisionID
	}

	decisions, err := s.db.GetDecisionsByIDs(ctx, orgID, ids)
	if err != nil {
		return nil, fmt.Errorf("search: hydrate decisions: %w", err)
	}

	// The index is asynchronous. A project move can leave a valid ID
	// pointing outside this search until the outbox updates its payload.
	ids = ids[:0]
	for id, d := range decisions {
		if !matchesSearchFilters(d, filters) {
			delete(decisions, id)
			continue
		}
		ids = append(ids, id)
	}
	if len(ids) == 0 {
		return []model.SearchResult{}, nil
	}

	// Enrich only matching rows with outcome signals.
	signals, err := s.db.GetDecisionOutcomeSignalsBatch(ctx, ids, orgID, granted)
	if err != nil {
		return nil, fmt.Errorf("search: outcome signals: %w", err)
	}
	for id, sig := range signals {
		if d, ok := decisions[id]; ok {
			d.SupersessionVelocityHours = sig.SupersessionVelocityHours
			d.PrecedentCitationCount = sig.PrecedentCitationCount
			d.ConflictFate = sig.ConflictFate
			d.AgreementCount = sig.AgreementCount
			d.ConflictCount = sig.ConflictCount
			decisions[id] = d
		}
	}

	if granted != nil {
		visible, err := s.db.GetConflictSignalsBatchScoped(ctx, ids, orgID, granted)
		if err != nil {
			return nil, fmt.Errorf("search: visible conflict signals: %w", err)
		}
		for id, d := range decisions {
			d.ConflictFate = visible[id].Fate
			d.ConflictCount = visible[id].Open
			d.ConflictCitationBlocked = visible[id].BlockCitation
			d.AgreementCount = 0
			decisions[id] = d
		}
	}

	// Keep search available on failure, but distinguish unchecked hits
	// from decisions that have no direct feedback.
	assessments, aErr := s.db.GetManualAssessmentSummaryBatch(ctx, orgID, ids)
	if aErr != nil {
		s.logger.Warn("search: assessment summaries batch", "error", aErr)
	}
	for id, d := range decisions {
		d.AssessmentSummary = nil
		d.AssessmentUnavailable = aErr != nil
		if sum, ok := assessments[id]; ok && aErr == nil {
			d.AssessmentSummary = &sum
		}
		decisions[id] = d
	}

	// Build ReScore options: percentile normalization + signal contribution metrics.
	var opts *search.ReScoreOpts
	if s.percentileCache != nil || s.rescoreMetrics != nil {
		opts = &search.ReScoreOpts{Ctx: ctx}
		// An organization-wide distribution includes hidden authors.
		if granted == nil && s.percentileCache != nil {
			opts.Percentiles = s.percentileCache.Get(orgID)
		}
		if s.rescoreMetrics != nil {
			opts.Metrics = s.rescoreMetrics
		}
	}

	return search.ReScore(results, decisions, limit, opts), nil
}

// validateEmbeddingDims checks that the vector has the expected number of dimensions.
func (s *Service) validateEmbeddingDims(v pgvector.Vector) error {
	expected := s.embedder.Dimensions()
	got := len(v.Slice())
	if got != expected {
		return fmt.Errorf("%w: got %d, want %d", ErrEmbeddingDimMismatch, got, expected)
	}
	return nil
}

// isZeroVector returns true if all elements of the vector are zero (noop provider).
func isZeroVector(v pgvector.Vector) bool {
	for _, val := range v.Slice() {
		if val != 0 {
			return false
		}
	}
	return true
}

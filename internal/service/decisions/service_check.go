package decisions

import (
	"context"
	"errors"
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
	Resume       bool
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
	ref := strings.TrimSpace(input.Query)
	var requests []model.QueryRequest
	if key := model.BindingSearchKey(ref); key != "" {
		requests = append(requests, model.QueryRequest{Filters: filters, Limit: input.Limit, DeclaredBindingKey: key})
	} else if key := model.LiteralBindingKey(ref); key != "" {
		requests = append(requests, model.QueryRequest{Filters: filters, Limit: input.Limit, DeclaredBindingKey: key, DeclaredParameter: ref})
	}
	if name, _ := repositoryPath(ref); name != "" {
		// Prefer an exact source URI when the recorded reference includes
		// a line number or a leading ./ of its own.
		if ref != name {
			requests = append(requests, model.QueryRequest{Filters: filters, Limit: input.Limit, EvidencePath: ref})
		}
		requests = append(requests, model.QueryRequest{Filters: filters, Limit: input.Limit, EvidencePath: name})
		return requests
	}
	if len(ref) <= 512 && len(strings.Fields(ref)) >= 2 {
		// A repeated task can have completely different outcomes. Match its
		// entire title within this project and treat the results as leads.
		requests = append(requests, model.QueryRequest{Filters: filters, Limit: input.Limit, TaskTitle: ref})
	}
	if name := fileInQuestion(ref); name != "" {
		requests = append(requests, model.QueryRequest{Filters: filters, Limit: input.Limit, EvidencePath: name})
	} else if key := workReference(ref); key != "" {
		requests = append(requests, model.QueryRequest{Filters: filters, Limit: input.Limit, TaskReference: key})
	}
	return requests
}

var errHandoffChanged = errors.New("project history changed during resume, retry the check")

// Check retries a handoff once if a decision changed between the reads.
func (s *Service) Check(ctx context.Context, orgID uuid.UUID, input CheckInput) (model.CheckResponse, error) {
	page, err := s.check(ctx, orgID, input)
	if errors.Is(err, errHandoffChanged) {
		return s.check(ctx, orgID, input)
	}
	return page, err
}

// check looks up precedents first for a search. Browsing can load all
// three pages independently because its scope does not depend on matches.
func (s *Service) check(ctx context.Context, orgID uuid.UUID, input CheckInput) (model.CheckResponse, error) {
	if input.Limit <= 0 {
		input.Limit = 5
	}
	input.Query = strings.TrimSpace(input.Query)
	if input.Resume {
		if p := strings.TrimSpace(input.Project); p == "" || p == "*" || input.Query == "" {
			return model.CheckResponse{}, fmt.Errorf("resume requires a query and one project")
		}
		if input.Limit > 100 {
			return model.CheckResponse{}, fmt.Errorf("resume limit must be at most 100")
		}
	}
	filters := model.QueryFilters{}
	if input.DecisionType != "" {
		filters.DecisionType = &input.DecisionType
	}
	if input.AgentID != "" {
		filters.AgentIDs = []string{input.AgentID}
	}
	if input.Project != "" {
		filters.Project = &input.Project
	}

	resp := model.CheckResponse{Decisions: []model.Decision{}, BrowseOnly: input.Query == ""}
	if !authz.ScopeAgents(&filters, input.Granted) {
		return resp, nil
	}

	var wg sync.WaitGroup
	var queryErr, conflictErr, resolutionErr error
	var ids []uuid.UUID
	if resp.BrowseOnly {
		wg.Go(func() {
			resp.Decisions, _, queryErr = s.db.QueryDecisions(ctx, orgID, model.QueryRequest{
				Filters: filters, Include: []string{"alternatives"}, OrderBy: "valid_from", OrderDir: "desc", SkipTotal: true, Limit: input.Limit,
			})
		})
	} else {
		if err := s.lookupCheck(ctx, orgID, input, filters, &resp); err != nil {
			return model.CheckResponse{}, err
		}
		for _, d := range resp.Decisions {
			if d.ID != uuid.Nil {
				ids = append(ids, d.ID)
			}
		}
	}

	if input.Resume && len(resp.Decisions) < input.Limit {
		wg.Go(func() {
			resp.RecentActivity, queryErr = s.recentActivity(ctx, orgID, input, filters, ids)
		})
	}
	// An empty ID filter means an unrestricted page. Never use it for
	// an empty search or a match with no usable ID.
	if resp.BrowseOnly || len(ids) > 0 {
		wg.Go(func() {
			resp.Conflicts, conflictErr = s.listCheckConflicts(ctx, orgID, ids, input)
		})
		if input.DecisionType != "" && !resp.PartialMatch {
			wg.Go(func() {
				resp.PriorResolutions, resolutionErr = s.db.ListCheckResolutions(ctx, orgID, storage.ResolutionScope{
					DecisionType: input.DecisionType, Project: input.Project, AgentID: input.AgentID,
					Granted: input.Granted, DecisionIDs: ids,
				}, input.Limit)
			})
		}
	}
	wg.Wait()
	if queryErr != nil {
		return model.CheckResponse{}, fmt.Errorf("check: query: %w", queryErr)
	}
	if conflictErr != nil {
		s.logger.Warn("check: list conflicts", "error", conflictErr)
		resp.Conflicts = nil
		resp.ConflictsUnavailable = true
	}
	if resolutionErr != nil {
		s.logger.Warn("check: get prior resolutions", "error", resolutionErr)
		resp.PriorResolutions = nil
		resp.ConflictsUnavailable = true
	}
	if resp.Decisions == nil {
		resp.Decisions = []model.Decision{}
	}
	resp.HasPrecedent = len(resp.Decisions) > 0
	if resp.HasPrecedent {
		suggestions, err := s.currentSupersedesSuggestions(ctx, orgID, resp.Decisions)
		if err != nil {
			resp.PrecedentSignalsUnavailable = true
			s.logger.Warn("check: list supersedes suggestions", "error", err)
		} else {
			resp.SupersedesSuggestions = suggestions
		}
	}
	return resp, nil
}

// recentActivity uses the same authorized scope as search. Keep matches
// separate so recency cannot change citation advice, conflicts or counts.
func (s *Service) recentActivity(ctx context.Context, orgID uuid.UUID, input CheckInput, filters model.QueryFilters, matches []uuid.UUID) ([]model.Decision, error) {
	// Look back one extra page so a run of automatically recorded
	// commits doesn't push every deliberate choice out of the handoff.
	rows, _, err := s.db.QueryDecisions(ctx, orgID, model.QueryRequest{
		Filters: filters, OrderBy: "valid_from", OrderDir: "desc", SkipTotal: true, Limit: 2 * input.Limit,
	})
	if err != nil {
		return nil, err
	}
	slots := input.Limit - len(matches)
	page := rows[:0]
	var commits []model.Decision
	for _, d := range rows {
		if d.Outcome == model.ErasedSentinel || (input.Granted != nil && !input.Granted[d.AgentID]) || slices.Contains(matches, d.ID) {
			continue
		}
		if model.IsAutoHook(d.AgentContext) {
			if len(commits) < slots && model.WithoutGitTrailers(d.Outcome) != "" {
				commits = append(commits, d)
			}
			continue
		}
		page = append(page, d)
		if len(page) == slots {
			break
		}
	}
	page = append(page, commits[:min(len(commits), slots-len(page))]...)
	// A concurrent edit could otherwise put a rule in the matches and
	// its replacement in recent activity. Verify both lists in one read.
	if len(matches) > 0 {
		ids := slices.Clone(matches)
		for _, d := range page {
			ids = append(ids, d.ID)
		}
		active, err := s.db.GetDecisionsByIDs(ctx, orgID, ids)
		if err != nil {
			return nil, err
		}
		for _, id := range ids {
			if d, ok := active[id]; !ok || d.Outcome == model.ErasedSentinel || !matchesSearchFilters(d, filters) {
				return nil, errHandoffChanged
			}
		}
	}
	if err := s.EnrichHistory(ctx, orgID, page, input.Granted); err != nil {
		return nil, err
	}
	return page, nil
}

func (s *Service) lookupCheck(ctx context.Context, orgID uuid.UUID, input CheckInput, filters model.QueryFilters, resp *model.CheckResponse) error {
	// A pasted decision ID identifies one record. Falling through on a
	// miss could show an unrelated decision that happened to quote it.
	if len(input.Query) == 36 {
		if id, err := uuid.Parse(input.Query); err == nil {
			resp.DecisionIDLookup = true
			rows, err := s.db.GetDecisionsByIDs(ctx, orgID, []uuid.UUID{id})
			if err != nil {
				return fmt.Errorf("check: decision ID: %w", err)
			}
			if d, ok := rows[id]; ok && d.Outcome != model.ErasedSentinel && matchesSearchFilters(d, filters) {
				resp.Decisions = []model.Decision{d}
			}
			return nil
		}
	}
	for _, req := range input.exactLookups(filters) {
		// Only declaration checks need the total to detect unseen values.
		req.SkipTotal = req.DeclaredBindingKey == ""
		rows, total, err := s.db.QueryDecisions(ctx, orgID, req)
		if err != nil {
			return fmt.Errorf("check: exact reference: %w", err)
		}
		if len(rows) == 0 {
			// Do not substitute #420 for #42 or an unrelated vector
			// match for a ticket. A bare key can also name a technical
			// subject such as SHA-256, so retain topic search there.
			if req.TaskReference != "" && (!taskReference.MatchString(input.Query) || strings.HasPrefix(input.Query, "ISSUE-")) {
				return nil
			}
			continue
		}
		resp.Decisions = rows
		resp.DeclaredBindingKey = req.DeclaredBindingKey
		resp.BindingMatchesIncomplete = req.DeclaredBindingKey != "" && total > len(rows)
		resp.EvidencePathMatch = req.EvidencePath != ""
		resp.TaskReferenceMatch = req.TaskReference != "" || req.TaskTitle != ""
		resp.PartialMatch = resp.EvidencePathMatch || resp.TaskReferenceMatch || req.DeclaredParameter != ""
		return nil
	}

	// Filter lookalikes before trimming the page, so a newer .bak
	// mention cannot crowd out the actual file at limit one.
	limit := input.Limit
	_, explicitPath := repositoryPath(input.Query)
	reference := explicitPath || taskReference.MatchString(input.Query)
	if reference {
		limit = max(limit, 20)
	}
	matches, partial, err := s.checkQueryMatches(ctx, orgID, input.Query, filters, limit, input.Granted)
	if err != nil {
		return err
	}
	if reference {
		matches = referenceFallback(input.Query, matches)
		matches = matches[:min(input.Limit, len(matches))]
		partial = len(matches) > 0
	}
	resp.Decisions, resp.PartialMatch = matches, partial
	return nil
}

func (s *Service) checkQueryMatches(ctx context.Context, orgID uuid.UUID, query string, filters model.QueryFilters, limit int, granted map[string]bool) ([]model.Decision, bool, error) {
	terms := taskTerms(query)
	wordCount := len(strings.Fields(query))
	// Semantic similarity and tokenization can both lose an exclusion,
	// a number or an identifier. Don't certify a compound constraint.
	constrained := wordCount > 1 && constrainedTask.MatchString(query) || workReference(query) != ""
	// Keep vector ranking and the caller's limit intact. Weak vector hits
	// are only a reason to retry exact text, never to lower its threshold.
	vectors, err := s.searchVectors(ctx, orgID, query, filters, limit, granted)
	if err != nil {
		return nil, false, fmt.Errorf("check: search: %w", err)
	}
	var matches []model.Decision
	for _, sr := range vectors {
		if sr.SimilarityScore >= 0.3 {
			matches = append(matches, sr.Decision)
		}
	}
	if len(matches) > 0 {
		// A vector score alone cannot verify a topic. With no usable
		// prose terms, require a literal single-word subject for a hint.
		if len(terms) == 0 {
			covered := wordCount == 1 && slices.Contains(words(matches[0].Outcome), strings.ToLower(query))
			return matches, constrained || !covered, nil
		}
		return matches, constrained || promoteTopic(matches[:1], terms), nil
	}

	// Compare a small lexical page before truncating, even at limit one.
	filters.FullTextOnly = len(terms) > 0 && wordCount >= 3
	fetch := limit
	if len(terms) > 0 {
		fetch = max(limit, 20)
	}
	results, err := s.db.SearchDecisionsByText(ctx, orgID, query, filters, fetch)
	if err != nil {
		return nil, false, fmt.Errorf("check: search: %w", err)
	}
	loose := false
	for _, sr := range results {
		// Full-text ranks can be near zero even for literal matches. The
		// PostgreSQL substring fallback may match only one of several words.
		if sr.FullTextMatch {
			matches = append(matches, sr.Decision)
		} else if len(vectors) == 0 && !filters.FullTextOnly && sr.SimilarityScore >= 0.3 {
			loose = wordCount > 1
			matches = append(matches, sr.Decision)
		}
	}
	if len(matches) > 0 {
		partial := promoteTopic(matches, terms)
		return matches[:min(limit, len(matches))], constrained || loose || partial, nil
	}
	if !filters.FullTextOnly {
		return nil, false, nil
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
func (s *Service) listCheckConflicts(ctx context.Context, orgID uuid.UUID, ids []uuid.UUID, input CheckInput) ([]model.DecisionConflict, error) {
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
	f.DecisionIDs = ids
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
	if semantic {
		hits, err := s.searchVectors(ctx, orgID, query, filters, limit, granted)
		if err != nil || len(hits) > 0 {
			return hits, err
		}
	}
	return s.db.SearchDecisionsByText(ctx, orgID, query, filters, limit)
}

// Both callers scope filters to grants before searching. Empty or stale
// index results allow text fallback. Authoritative read errors propagate.
func (s *Service) searchVectors(ctx context.Context, orgID uuid.UUID, query string, filters model.QueryFilters, limit int, granted map[string]bool) ([]model.SearchResult, error) {
	if s.searcher == nil || s.isNoopEmbedder() {
		return nil, nil
	}
	if err := s.searcher.Healthy(ctx); err != nil {
		s.logger.Debug("search: qdrant unhealthy, using text search", "error", err)
		return nil, nil
	}
	start := time.Now()
	emb, err := s.embedder.Embed(ctx, query)
	if err != nil {
		s.logger.Warn("search: embedding failed, falling back to text", "error", err)
		return nil, nil
	}
	if isZeroVector(emb) {
		return nil, nil
	}
	s.embeddingDuration.Record(ctx, float64(time.Since(start).Milliseconds()))
	start = time.Now()
	results, err := s.searcher.Search(ctx, orgID, emb.Slice(), filters, limit)
	s.searchDuration.Record(ctx, float64(time.Since(start).Milliseconds()))
	if err != nil {
		s.logger.Warn("search: qdrant query failed, falling back to text", "error", err)
		return nil, nil
	}
	return s.hydrateAndReScore(ctx, orgID, results, filters, limit, granted)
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
// and ranks them by relevance, feedback and recency.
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
	assessments, aErr := s.db.GetDecisionFeedbackBatch(ctx, orgID, ids)
	if aErr != nil {
		s.logger.Warn("search: assessment summaries batch", "error", aErr)
	}
	for id, d := range decisions {
		d.AssessmentSummary = nil
		d.AssessmentUnavailable = aErr != nil
		if sum, ok := assessments[id]; ok && aErr == nil {
			sum.ApplyTo(&d)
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

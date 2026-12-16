//go:build !lite

package conflicts

import (
	"context"
	"sort"
	"time"

	"github.com/google/uuid"
	"github.com/pgvector/pgvector-go"

	"github.com/ashita-ai/akashi/internal/model"
	"github.com/ashita-ai/akashi/internal/storage"
)

// bindingStore is the minimal storage surface needed by scoreBindings,
// extracted as an interface so binding collision aggregation, persistence,
// grouping, and pair-skipping can be unit-tested without Postgres.
type bindingStore interface {
	GetBindingsByDecision(ctx context.Context, decisionID, orgID uuid.UUID) ([]model.Binding, error)
	FindConflictingBindings(ctx context.Context, decisionID, orgID uuid.UUID, bindings []model.Binding) ([]storage.ConflictingBinding, error)
	FindOrCreateTopicGroup(ctx context.Context, orgID uuid.UUID, agentA, agentB string, conflictKind model.ConflictKind, decisionType string, topicEmbedding pgvector.Vector, earliestPossibleAt *time.Time) (uuid.UUID, error)
	UpsertScoredConflict(ctx context.Context, c model.DecisionConflict) (uuid.UUID, bool, error)
}

// buildBindingConflicts aggregates raw binding collisions for decision d by
// OtherDecisionID so multiple colliding parameters between the same decision
// pair produce ONE conflict record (instead of clobbering on UNIQUE(decision_a_id,
// decision_b_id)). Each conflict preserves the other decision's real decision
// type and outcome and receives a computed severity (with Category: "factual").
func buildBindingConflicts(
	d model.Decision,
	orgID uuid.UUID,
	bindings []model.Binding,
	raw []storage.ConflictingBinding,
) []model.DecisionConflict {
	if len(bindings) == 0 || len(raw) == 0 {
		return nil
	}

	// Index the decision's own bindings by canonical key so recorded conflicts
	// name each parameter and value as the agent wrote them.
	own := make(map[string]model.Binding, len(bindings))
	for _, b := range bindings {
		key := b.ParameterKey
		valKey := b.ValueKey
		if key == "" || valKey == "" {
			probe := b
			if err := probe.Canonicalize(); err != nil {
				continue
			}
			b = probe
			key = b.ParameterKey
		}
		own[key] = b
	}

	var otherOrder []uuid.UUID
	others := make(map[uuid.UUID]storage.ConflictingBinding)
	grouped := make(map[uuid.UUID][]bindingCollision)
	seenParam := make(map[uuid.UUID]map[string]bool)

	for _, c := range raw {
		paramKey := canonicalOf(c.Parameter, own)
		if paramKey == "" {
			continue
		}
		mine := own[paramKey]

		// Defense in depth: skip rows whose canonicalized value matches ours.
		otherProbe := model.Binding{Parameter: mine.Parameter, Value: c.OtherValue}
		if err := otherProbe.Canonicalize(); err == nil && otherProbe.ComparisonValueKey() == mine.ComparisonValueKey() {
			continue
		}
		// Skip known string-equality false positives (prose elaborations and
		// disjoint-ticket append-only section counters) so they are not forced
		// into deterministic binding_v1; in Cloud they remain eligible for the
		// LLM judge if semantically close.
		if IsNonContradictoryBindingMismatch(paramKey, mine.Value, c.OtherValue, d.Outcome, c.OtherOutcome) {
			continue
		}

		if seenParam[c.OtherDecisionID] == nil {
			seenParam[c.OtherDecisionID] = make(map[string]bool)
			others[c.OtherDecisionID] = c
			otherOrder = append(otherOrder, c.OtherDecisionID)
		}
		if seenParam[c.OtherDecisionID][paramKey] {
			continue
		}
		seenParam[c.OtherDecisionID][paramKey] = true
		grouped[c.OtherDecisionID] = append(grouped[c.OtherDecisionID], bindingCollision{
			ParameterKey: mine.ParameterKey, Parameter: mine.Parameter,
			Value: mine.Value, OtherValue: c.OtherValue,
			Provenance: mine.Provenance, OtherProvenance: c.OtherProvenance,
		})
	}

	out := make([]model.DecisionConflict, 0, len(otherOrder))
	for _, otherID := range otherOrder {
		cols := grouped[otherID]
		if len(cols) == 0 {
			continue
		}
		sort.Slice(cols, func(i, j int) bool {
			return cols[i].ParameterKey < cols[j].ParameterKey
		})

		first := others[otherID]
		question, explanation := formatBindingCollisionText(d.AgentID, first.OtherAgentID, d.ID, otherID, cols)

		kind := model.ConflictKindCrossAgent
		if d.AgentID == first.OtherAgentID {
			kind = model.ConflictKindSelfContradiction
		}

		decisionTypeB := first.OtherDecisionType
		computedSev := ComputeSeverity(SeverityInput{
			DecisionTypeA: d.DecisionType,
			DecisionTypeB: decisionTypeB,
			ConfidenceA:   d.Confidence,
			Category:      "factual",
		})
		if computedSev == "" {
			computedSev = "medium"
		}

		var earliestAt *time.Time
		if !d.TransactionTime.IsZero() {
			t := d.TransactionTime
			earliestAt = &t
		}

		out = append(out, model.DecisionConflict{
			ConflictKind:       kind,
			DecisionAID:        d.ID,
			DecisionBID:        otherID,
			OrgID:              orgID,
			AgentA:             d.AgentID,
			AgentB:             first.OtherAgentID,
			DecisionTypeA:      d.DecisionType,
			DecisionTypeB:      decisionTypeB,
			OutcomeA:           d.Outcome,
			OutcomeB:           first.OtherOutcome,
			ScoringMethod:      bindingConflictScoringMethod(cols),
			Relationship:       ptr("contradiction"),
			Explanation:        &explanation,
			Category:           ptr("factual"),
			Severity:           &computedSev,
			Status:             "open",
			DisputedQuestion:   &question,
			EarliestPossibleAt: earliestAt,
			ProjectA:           d.Project,
			ProjectB:           first.OtherProject,
		})
	}
	return out
}

// scoreBindings finds decisions that bind one or more of this decision's
// parameters to a different value, records one aggregated conflict per colliding
// decision pair, and returns the set of colliding OtherDecisionIDs so the
// Qdrant/LLM loop can skip them. The second result is false if any lookup
// or write failed and scoring needs another attempt.
func (s *Scorer) scoreBindings(ctx context.Context, d model.Decision, orgID uuid.UUID) (map[uuid.UUID]struct{}, bool) {
	return s.scoreBindingsWithStore(ctx, s.db, d, orgID)
}

func (s *Scorer) scoreBindingsWithStore(ctx context.Context, store bindingStore, d model.Decision, orgID uuid.UUID) (map[uuid.UUID]struct{}, bool) {
	bindings, err := store.GetBindingsByDecision(ctx, d.ID, orgID)
	if err != nil {
		s.logger.Warn("conflict scorer: load bindings failed", "error", err, "decision", d.ID)
		return nil, false
	}
	if len(bindings) == 0 {
		return nil, true
	}

	raw, err := store.FindConflictingBindings(ctx, d.ID, orgID, bindings)
	if err != nil {
		s.logger.Warn("conflict scorer: binding conflict query failed", "error", err, "decision", d.ID)
		return nil, false
	}

	built := buildBindingConflicts(d, orgID, bindings, raw)
	if len(built) == 0 {
		return nil, true
	}

	complete := true
	collided := make(map[uuid.UUID]struct{}, len(built))
	for _, conflict := range built {
		if d.Embedding != nil {
			groupID, grpErr := store.FindOrCreateTopicGroup(ctx,
				orgID, d.AgentID, conflict.AgentB, conflict.ConflictKind,
				d.DecisionType, *d.Embedding,
				conflict.EarliestPossibleAt,
			)
			if grpErr != nil {
				s.logger.Warn("conflict scorer: binding topic group lookup failed",
					"error", grpErr, "decision_a", d.ID, "decision_b", conflict.DecisionBID)
			} else {
				conflict.GroupID = &groupID
			}
		}

		collided[conflict.DecisionBID] = struct{}{}
		_, inserted, err := store.UpsertScoredConflict(ctx, conflict)
		if err != nil {
			s.logger.Warn("conflict scorer: insert binding conflict failed",
				"error", err, "decision_a", d.ID, "decision_b", conflict.DecisionBID)
			complete = false
			continue
		}
		if !inserted {
			continue
		}
		if s.metrics.bindingConflicts != nil {
			s.metrics.bindingConflicts.Add(ctx, 1)
		}
		s.logger.Info("conflict scorer: binding conflict",
			"scoring_method", conflict.ScoringMethod,
			"question", derefString(conflict.DisputedQuestion),
			"severity", derefString(conflict.Severity),
			"decision_a", d.ID, "decision_b", conflict.DecisionBID)
	}
	return collided, complete
}

// canonicalOf maps a stored parameter string back to the canonical key used in
// the caller's own binding map. The query returns the OTHER decision's spelling
// of the parameter, which may differ in case or separators from ours even
// though both canonicalize identically.
func canonicalOf(parameter string, own map[string]model.Binding) string {
	probe := model.Binding{Parameter: parameter, Value: "x"}
	if err := probe.Canonicalize(); err != nil {
		return ""
	}
	if _, ok := own[probe.ParameterKey]; ok {
		return probe.ParameterKey
	}
	return ""
}

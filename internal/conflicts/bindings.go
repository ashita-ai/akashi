//go:build !lite

package conflicts

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/pgvector/pgvector-go"

	"github.com/ashita-ai/akashi/internal/model"
	"github.com/ashita-ai/akashi/internal/storage"
)

// scoringMethodBinding marks conflicts found by joining declared bindings
// rather than by scoring text. Keeping it distinct from the LLM methods and
// from automatically extracted bindings is what lets each channel be measured
// separately: a declared binding conflict has no extractor/judge
// false-positive rate to estimate, and averaging it into extracted or LLM
// numbers would flatter them.
const (
	scoringMethodBinding          = "binding_v1"
	scoringMethodBindingExtracted = "binding_extracted_v1"
)

// bindingConflictScoringMethod returns scoringMethodBinding when every
// colliding parameter pair has declared (non-extracted) provenance on both
// sides, and scoringMethodBindingExtracted whenever any colliding binding on
// either side was automatically extracted.
func bindingConflictScoringMethod(cols []bindingCollision) string {
	for _, col := range cols {
		if col.mine.Provenance == model.BindingProvenanceExtracted ||
			col.other.OtherProvenance == model.BindingProvenanceExtracted {
			return scoringMethodBindingExtracted
		}
	}
	return scoringMethodBinding
}

// bindingStore is the minimal storage surface needed by scoreBindings,
// extracted as an interface so binding collision aggregation, persistence,
// grouping, notification, and pair-skipping can be unit-tested without Postgres.
type bindingStore interface {
	GetBindingsByDecision(ctx context.Context, decisionID, orgID uuid.UUID) ([]model.Binding, error)
	FindConflictingBindings(ctx context.Context, decisionID, orgID uuid.UUID, bindings []model.Binding) ([]storage.ConflictingBinding, error)
	FindOrCreateTopicGroup(ctx context.Context, orgID uuid.UUID, agentA, agentB string, conflictKind model.ConflictKind, decisionType string, topicEmbedding pgvector.Vector, topicLabel string, earliestPossibleAt *time.Time) (uuid.UUID, error)
	InsertScoredConflict(ctx context.Context, c model.DecisionConflict) (uuid.UUID, error)
	Notify(ctx context.Context, channel, payload string) error
}

type bindingCollision struct {
	mine  model.Binding
	other storage.ConflictingBinding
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
		if err := otherProbe.Canonicalize(); err == nil && otherProbe.ValueKey == mine.ValueKey {
			continue
		}

		if seenParam[c.OtherDecisionID] == nil {
			seenParam[c.OtherDecisionID] = make(map[string]bool)
			otherOrder = append(otherOrder, c.OtherDecisionID)
		}
		if seenParam[c.OtherDecisionID][paramKey] {
			continue
		}
		seenParam[c.OtherDecisionID][paramKey] = true
		grouped[c.OtherDecisionID] = append(grouped[c.OtherDecisionID], bindingCollision{
			mine:  mine,
			other: c,
		})
	}

	out := make([]model.DecisionConflict, 0, len(otherOrder))
	for _, otherID := range otherOrder {
		cols := grouped[otherID]
		if len(cols) == 0 {
			continue
		}
		sort.Slice(cols, func(i, j int) bool {
			return cols[i].mine.ParameterKey < cols[j].mine.ParameterKey
		})

		first := cols[0].other
		question, explanation := formatBindingCollisionText(d.AgentID, cols)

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

func formatBindingCollisionText(agentA string, cols []bindingCollision) (question, explanation string) {
	if len(cols) == 1 {
		col := cols[0]
		question = fmt.Sprintf("the value of %s", col.mine.Parameter)
		explanation = fmt.Sprintf(
			"%s set %s to %q; %s set the same parameter to %q. Both decisions are current, so a reader has no way to know which value holds.",
			agentA, col.mine.Parameter, col.mine.Value, col.other.OtherAgentID, col.other.OtherValue)
		return question, explanation
	}

	params := make([]string, len(cols))
	clauses := make([]string, len(cols))
	for i, col := range cols {
		params[i] = col.mine.Parameter
		clauses[i] = fmt.Sprintf("%s (%s: %q vs %s: %q)",
			col.mine.Parameter, agentA, col.mine.Value, col.other.OtherAgentID, col.other.OtherValue)
	}
	question = fmt.Sprintf("the values of %s", strings.Join(params, ", "))
	explanation = fmt.Sprintf(
		"Conflicting parameter bindings: %s. Both decisions are current, so a reader has no way to know which values hold.",
		strings.Join(clauses, "; "))
	return question, explanation
}

// scoreBindings finds decisions that bind one or more of this decision's
// parameters to a different value, records one aggregated conflict per colliding
// decision pair, and returns the set of colliding OtherDecisionIDs so the
// Qdrant/LLM loop can skip them.
func (s *Scorer) scoreBindings(ctx context.Context, d model.Decision, orgID uuid.UUID) map[uuid.UUID]struct{} {
	return s.scoreBindingsWithStore(ctx, s.db, d, orgID)
}

func (s *Scorer) scoreBindingsWithStore(ctx context.Context, store bindingStore, d model.Decision, orgID uuid.UUID) map[uuid.UUID]struct{} {
	bindings, err := store.GetBindingsByDecision(ctx, d.ID, orgID)
	if err != nil {
		s.logger.Warn("conflict scorer: load bindings failed", "error", err, "decision", d.ID)
		return nil
	}
	if len(bindings) == 0 {
		return nil
	}

	raw, err := store.FindConflictingBindings(ctx, d.ID, orgID, bindings)
	if err != nil {
		s.logger.Warn("conflict scorer: binding conflict query failed", "error", err, "decision", d.ID)
		return nil
	}

	built := buildBindingConflicts(d, orgID, bindings, raw)
	if len(built) == 0 {
		return nil
	}

	collided := make(map[uuid.UUID]struct{}, len(built))
	for _, conflict := range built {
		if d.Embedding != nil {
			topicLabel := storage.TruncateOutcome(d.Outcome, 120)
			groupID, grpErr := store.FindOrCreateTopicGroup(ctx,
				orgID, d.AgentID, conflict.AgentB, conflict.ConflictKind,
				d.DecisionType, *d.Embedding, topicLabel,
				conflict.EarliestPossibleAt,
			)
			if grpErr != nil {
				s.logger.Warn("conflict scorer: binding topic group lookup failed",
					"error", grpErr, "decision_a", d.ID, "decision_b", conflict.DecisionBID)
			} else {
				conflict.GroupID = &groupID
			}
		}

		conflictID, err := store.InsertScoredConflict(ctx, conflict)
		if err != nil {
			s.logger.Warn("conflict scorer: insert binding conflict failed",
				"error", err, "decision_a", d.ID, "decision_b", conflict.DecisionBID)
			continue
		}
		collided[conflict.DecisionBID] = struct{}{}
		if s.metrics.bindingConflicts != nil {
			s.metrics.bindingConflicts.Add(ctx, 1)
		}
		if payloadBytes, err := json.Marshal(map[string]string{
			"source":      "binding",
			"org_id":      orgID.String(),
			"conflict_id": conflictID.String(),
			"agent_a":     conflict.AgentA,
			"agent_b":     conflict.AgentB,
		}); err == nil {
			if err := store.Notify(ctx, storage.ChannelConflicts, string(payloadBytes)); err != nil {
				s.logger.Debug("conflict scorer: binding notify failed", "error", err)
			}
		}
		s.logger.Info("conflict scorer: binding conflict",
			"scoring_method", conflict.ScoringMethod,
			"question", derefString(conflict.DisputedQuestion),
			"severity", derefString(conflict.Severity),
			"decision_a", d.ID, "decision_b", conflict.DecisionBID)
	}
	return collided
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

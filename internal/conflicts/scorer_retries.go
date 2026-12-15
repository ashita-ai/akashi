//go:build !lite

package conflicts

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/ashita-ai/akashi/internal/model"
	"github.com/ashita-ai/akashi/internal/storage"
)

// Bump the revision for changes in judge semantics not reflected in the prompt
// or configuration (e.g. a new verdict parser). Never fingerprint API keys.
var scoringPromptHash = sha256.Sum256([]byte(formatPrompt(ValidateInput{})))

var ollamaSchemaHash = sha256.Sum256([]byte(ollamaVerdictInstruction + ollamaVerdictSchema))

func providerVersion(provider any) string {
	switch v := provider.(type) {
	case *CascadingValidator:
		return fmt.Sprintf("cascade(%q,%q)", providerVersion(v.screen), providerVersion(v.confirm))
	case *OpenAIValidator:
		return "openai:" + v.model
	case *OllamaValidator:
		name := "ollama"
		if v.structured {
			// Parser v2 rejects duplicate keys previously accepted as successes.
			name = fmt.Sprintf("ollama(schema=%x,parser=2)", ollamaSchemaHash)
		}
		if v.think != nil {
			name += fmt.Sprintf("(think=%t)", *v.think)
		}
		return name + ":" + v.model
	case interface{ ScorerVersion() string }:
		return fmt.Sprintf("%T:%s", v, v.ScorerVersion())
	default:
		return fmt.Sprintf("%T", v)
	}
}

// ScoringVersion identifies the retry rows this worker can consume.
func (s *Scorer) ScoringVersion() string {
	provider := providerVersion(s.validator)
	if s.pairwiseScorer != nil {
		provider = "external:" + providerVersion(s.pairwiseScorer)
	}
	config := fmt.Sprintf("%x %q %q %g %g %g %g %g %g %g %g %d", scoringPromptHash, provider, providerVersion(s.crossEncoder),
		s.crossEncoderThreshold, s.threshold, s.claimTopicSimFloor, s.claimDivFloor,
		s.decisionTopicSimFloor, s.earlyExitFloor, s.outcomeSimFloor, s.decayLambda, s.maxGap)
	digest := sha256.Sum256([]byte(config))
	return fmt.Sprintf("v1-%x", digest[:16])
}

// A slow reasoning model can have a per-request deadline above the
// default five minutes. Both stages must fit within a single pair lease.
func validatorBudget(v Validator) time.Duration {
	switch provider := v.(type) {
	case *OpenAIValidator:
		return provider.timeout
	case *OllamaValidator:
		return provider.timeout
	case *CascadingValidator:
		return validatorBudget(provider.screen) + validatorBudget(provider.confirm)
	default:
		return 0
	}
}

func (s *Scorer) validationBudget() time.Duration {
	if s.pairwiseScorer != nil {
		return 5 * time.Minute
	}
	return max(5*time.Minute, validatorBudget(s.validator))
}

// commitValidation is shared by discovery and replay. A paid verdict counts as
// complete only after any required conflict write succeeds. A failed provider
// call counts as handled once the retry is durable, freeing the source decision.
func (s *Scorer) commitValidation(ctx context.Context, d model.Decision, refs []string, res validatedCandidate) (bool, error) {
	if res.err != nil && res.attempt == nil {
		return false, res.err
	}
	if res.attempt != nil {
		// Keep the result of a paid call even if the request that initiated it
		// ended while the remaining candidates were being judged.
		const writeBudget = 15 * time.Second
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(context.WithoutCancel(ctx), writeBudget)
		defer cancel()
		if res.isConflict || res.verdict.supersession != nil {
			if err := s.db.CheckScoringLease(ctx, res.attempt, writeBudget); err != nil {
				// A decision retired or was erased while the judge was running.
				// Discard its result before even generating a topic group label.
				if errors.Is(err, storage.ErrRevisedDecisions) {
					return false, s.finishAttempt(ctx, res.attempt, "")
				}
				return false, err
			}
		}
	}
	sc := res.candidate.sc
	var saved bool
	var err error
	failure := ""
	switch {
	case res.err != nil:
		failure = validationFailure(res.err)
	case res.verdict.supersession != nil:
		err = s.recordSupersedesSuggestionFromValidator(ctx, d, sc.cand, sc.topicSim, *res.verdict.supersession)
	case res.isConflict:
		saved, err = s.persistConflictVerdict(ctx, d, sc, res.verdict, refs, res.candidate.ticketRefsB, d.OrgID)
	}
	if err != nil {
		failure = "persistence"
	}
	if res.attempt == nil {
		return saved, err
	}
	return saved, s.finishAttempt(ctx, res.attempt, failure)
}

func validationFailure(err error) string {
	switch {
	case errors.Is(err, errModelUnavailable):
		return "model_unavailable"
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.Is(err, context.Canceled):
		return "cancelled"
	default:
		return "validation"
	}
}

func (s *Scorer) finishAttempt(ctx context.Context, attempt *storage.ScoringAttempt, failure string) error {
	status, err := s.db.FinishScoringPair(ctx, attempt, failure)
	if err == nil && failure != "" {
		s.logger.Warn("conflict scoring pair failed", "status", status, "org_id", attempt.OrgID,
			"source_id", attempt.SourceID, "candidate_id", attempt.CandidateID,
			"scorer_version", attempt.Version, "attempt", attempt.Attempts, "failure", failure)
	}
	return err
}

// retryPair targets the failed pair directly. Neither the ANN top K nor the
// hot-zone window can be relied on to contain it after an outage or restart.
func (s *Scorer) retryPair(ctx context.Context, pair storage.ScoringPair) error {
	attempt, err := s.db.BeginScoringPair(ctx, pair, true, s.validationBudget())
	if err != nil || attempt == nil {
		return err
	}
	d, candidate, err := s.loadRetryPair(ctx, pair)
	if err != nil {
		failure := "load"
		if errors.Is(err, storage.ErrNotFound) {
			// Retired, purged or no longer linked. No decision content is sent.
			failure = ""
		}
		return s.finishAttempt(ctx, attempt, failure)
	}
	scored, _, err := s.scoreAndRankCandidates(ctx, d, pair.OrgID, []model.Decision{candidate}, nil, nil, nil)
	if err != nil {
		return s.finishAttempt(ctx, attempt, "load")
	}
	if len(scored) == 0 {
		return s.finishAttempt(ctx, attempt, "")
	}
	refs := extractTicketRefs(d)
	res := validatedCandidate{attempt: attempt, candidate: candidateToValidate{sc: scored[0], ticketRefsB: extractTicketRefs(candidate)}}
	res.verdict, res.isConflict, res.err = s.validateCandidatePair(ctx, d, scored[0], refs, res.candidate.ticketRefsB, false)
	_, err = s.commitValidation(ctx, d, refs, res)
	return err
}

// Rehydrate from current, tenant-scoped rows. A project link may have been
// removed or a decision moved since the failed attempt.
func (s *Scorer) loadRetryPair(ctx context.Context, pair storage.ScoringPair) (model.Decision, model.Decision, error) {
	d, err := s.db.GetDecisionForScoring(ctx, pair.SourceID, pair.OrgID)
	if err != nil {
		return d, model.Decision{}, err
	}
	c, err := s.db.GetDecisionForScoring(ctx, pair.CandidateID, pair.OrgID)
	if err != nil {
		return d, c, err
	}
	from, to := derefString(d.Project), derefString(c.Project)
	if from != to {
		if from == "" || to == "" {
			return d, c, storage.ErrNotFound
		}
		linked, err := s.db.LinkedProjects(ctx, pair.OrgID, from, "conflict_scope")
		if err != nil {
			return d, c, err
		}
		if !slices.Contains(linked, to) {
			return d, c, storage.ErrNotFound
		}
	}
	// A new lineage edge can connect two still-live decisions during the
	// backoff interval. Apply the same exclusion as fresh discovery.
	chain, err := s.db.GetRevisionChainIDs(ctx, d.ID, pair.OrgID)
	if err != nil {
		return d, c, err
	}
	if slices.Contains(chain, c.ID) {
		return d, c, storage.ErrNotFound
	}
	if d.Embedding == nil || c.Embedding == nil || d.OutcomeEmbedding == nil || c.OutcomeEmbedding == nil {
		return d, c, errors.New("scoring pair missing embeddings")
	}
	return d, c, nil
}

package conflicts

import "time"

// This file holds symbols that are shared between the cloud scorer (scorer.go,
// build tag !lite) and the lite-compiled members of the package — validator.go,
// which carries no build tag and so is compiled in BOTH the cloud binary and
// the SQLite/MCP lite binary (cmd/akashi-local, built with -tags lite per
// ADR-009).
//
// They must live in an untagged file: when scorer.go is excluded from the lite
// build, any symbol it defines disappears, so a definition referenced by the
// always-compiled validator.go would leave the lite build undefined.

// reviewTypes are decision types that represent analysis/review/investigation work.
//
// Shared: keyed by the cloud scorer's isTemporalReassessment /
// isDirectionalWorkflowPair and by validator.go (lite-compiled) when it gates
// the temporal-reassessment hint.
var reviewTypes = map[string]bool{
	"code_review":   true,
	"assessment":    true,
	"investigation": true,
	"review":        true,
	"analysis":      true,
	"audit":         true,
}

// temporalReassessmentWindow is the minimum time delta between two
// review-type decisions on the same project for the pair to be treated as a
// re-measurement rather than a contradiction. Quantitative observations
// (FP rates, scores, percentages) are time-bound — a snapshot taken weeks
// later does not contradict an earlier snapshot just because the numbers
// moved. 7 days matches the SessionStart "recent" window used elsewhere
// for conflict-relevance filtering.
//
// Shared: applied by the cloud scorer's isTemporalReassessment and referenced
// by validator.go (lite-compiled).
const temporalReassessmentWindow = 7 * 24 * time.Hour

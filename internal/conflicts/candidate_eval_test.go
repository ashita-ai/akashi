package conflicts

import (
	"fmt"
	"math"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAssignGoldSplit_DeterministicSymmetricBalanced(t *testing.T) {
	// Order invariance: (a, b) and (b, a) must always receive the same split.
	for i := range 200 {
		a := fmt.Sprintf("dec-%04d-a", i)
		b := fmt.Sprintf("dec-%04d-b", i)
		assert.Equal(t, AssignGoldSplit(a, b), AssignGoldSplit(b, a))
	}

	// Approximate 60/20/20 balance across 5,000 synthetic pairs.
	counts := map[GoldSplit]int{}
	const n = 5000
	for i := range n {
		s := AssignGoldSplit(fmt.Sprintf("a-%d", i), fmt.Sprintf("b-%d", i))
		counts[s]++
	}
	assert.InDelta(t, 0.60, float64(counts[SplitDev])/n, 0.03)
	assert.InDelta(t, 0.20, float64(counts[SplitValidation])/n, 0.03)
	assert.InDelta(t, 0.20, float64(counts[SplitLockedBlind])/n, 0.03)
}

func TestValidateSplitAccess_EnforcesHoldoutLock(t *testing.T) {
	require.NoError(t, ValidateSplitAccess(SplitDev, false))
	require.NoError(t, ValidateSplitAccess(SplitValidation, false))
	require.NoError(t, ValidateSplitAccess(SplitAll, false))

	err := ValidateSplitAccess(SplitLockedBlind, false)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "locked")

	require.NoError(t, ValidateSplitAccess(SplitLockedBlind, true))
}

// TestEvaluateCandidateAudit_IPWRecoversTrueRecall verifies Horvitz-Thompson
// inverse-probability weighting under Akashi's operating regime:
//   - 1000 surviving pairs (w=1): 60 true contradictions (40 TP, 20 FN), 40 FP, 900 TN
//   - 1200 total suppressed pairs sampled at p=0.05 (60 sampled, w=20):
//     2 of the 60 sampled suppressed pairs are genuine contradictions => 40 estimated missed.
//
// True end-to-end positives = 60 + 40 = 100.
// Naive post-filter recall = 40/60 = 66.7% (inflated!).
// Unbiased IPW recall = 40/(60+40) = 40.0%.
// Surviving precision = 40/(40+40) = 50.0% with exact Wilson 95% CI.
func TestEvaluateCandidateAudit_IPWRecoversTrueRecall(t *testing.T) {
	var obs []CandidateAuditObservation
	addSurv := func(prefix string, count int, exp, pred bool) {
		for i := range count {
			obs = append(obs, CandidateAuditObservation{
				DecisionAID:            fmt.Sprintf("%s-a-%04d", prefix, i),
				DecisionBID:            fmt.Sprintf("%s-b-%04d", prefix, i),
				Stratum:                StratumSurviving,
				InclusionProb:          1.0,
				Split:                  SplitDev,
				ExpectedContradiction:  exp,
				PredictedContradiction: pred,
			})
		}
	}
	addSurv("tp", 40, true, true)
	addSurv("fn", 20, true, false)
	addSurv("fp", 40, false, true)
	addSurv("tn", 900, false, false)

	// 60 suppressed pairs sampled at 5% (w=20): 2 missed contradictions across
	// two rules (40 total estimated missed).
	for i := range 35 {
		obs = append(obs, CandidateAuditObservation{
			DecisionAID:           fmt.Sprintf("supp-dr-a-%04d", i),
			DecisionBID:           fmt.Sprintf("supp-dr-b-%04d", i),
			Stratum:               StratumSuppressed,
			InclusionProb:         0.05,
			FilterRule:            "disjoint_resource",
			Split:                 SplitDev,
			ExpectedContradiction: i < 2, // 2 missed in 35 sampled
		})
	}
	for i := range 25 {
		obs = append(obs, CandidateAuditObservation{
			DecisionAID:           fmt.Sprintf("supp-wf-a-%04d", i),
			DecisionBID:           fmt.Sprintf("supp-wf-b-%04d", i),
			Stratum:               StratumSuppressed,
			InclusionProb:         0.05,
			FilterRule:            "workflow",
			Split:                 SplitDev,
			ExpectedContradiction: false,
		})
	}

	rep, err := EvaluateCandidateAudit(obs, CandidateAuditOptions{
		Split:            SplitDev,
		BootstrapSamples: 1000,
		Seed:             42,
		MinRuleSample:    30,
	})
	require.NoError(t, err)

	assert.Equal(t, 1060, rep.TotalObservations)
	assert.Equal(t, 1000, rep.SurvivingCount)
	assert.Equal(t, 60, rep.SuppressedCount)
	assert.InDelta(t, 2200.0, rep.TotalWeight, 1e-9)
	assert.InDelta(t, 40.0, rep.WeightedTP, 1e-9)
	assert.InDelta(t, 20.0, rep.WeightedFNSurviving, 1e-9)
	assert.InDelta(t, 40.0, rep.WeightedFNSuppressed, 1e-9)

	// Surviving precision with Wilson 95% CI.
	assert.True(t, rep.PrecisionMeasurable)
	assert.InDelta(t, 0.50, rep.Precision, 1e-9)
	wantLo, wantHi, err := WilsonInterval(40, 80, wilsonZ95)
	require.NoError(t, err)
	assert.InDelta(t, wantLo, rep.PrecisionWilsonLo, 1e-9)
	assert.InDelta(t, wantHi, rep.PrecisionWilsonHi, 1e-9)

	// Naive recall overestimates (66.7%), IPW recovers true 40.0%.
	assert.InDelta(t, 40.0/60.0, rep.NaiveRecall, 1e-9)
	assert.True(t, rep.IPWRecallMeasurable)
	assert.InDelta(t, 0.40, rep.IPWRecall, 1e-9)
	assert.Less(t, rep.IPWRecallBootLo, rep.IPWRecall)
	assert.Greater(t, rep.IPWRecallBootHi, rep.IPWRecall)

	// IPW prevalence = 100 / 2200 ≈ 4.545%.
	assert.InDelta(t, 100.0/2200.0, rep.IPWPrevalence, 1e-9)
	assert.Less(t, rep.IPWPrevalenceBootLo, rep.IPWPrevalence)
	assert.Greater(t, rep.IPWPrevalenceBootHi, rep.IPWPrevalence)

	// Effective sample size reflects the variance penalty of w=20 weights:
	// sumW = 2200, sumW2 = 1000*1 + 60*400 = 25000 => n_eff = 2200^2 / 25000 = 193.6.
	assert.InDelta(t, 193.6, rep.EffectiveSampleSize, 1e-6)

	// Per-rule suppression stats and underpowered flagging.
	require.Len(t, rep.ByRule, 2)
	assert.Equal(t, "disjoint_resource", rep.ByRule[0].Rule)
	assert.Equal(t, 35, rep.ByRule[0].SampledLabeled)
	assert.Equal(t, 2, rep.ByRule[0].SuppressedContradictions)
	assert.InDelta(t, 40.0, rep.ByRule[0].EstimatedMissed, 1e-9)
	assert.False(t, rep.ByRule[0].Underpowered)
	assert.Greater(t, rep.ByRule[0].FNRWilsonHi, rep.ByRule[0].FalseNegativeRate)

	assert.Equal(t, "workflow", rep.ByRule[1].Rule)
	assert.Equal(t, 25, rep.ByRule[1].SampledLabeled)
	assert.Equal(t, 0, rep.ByRule[1].SuppressedContradictions)
	assert.True(t, rep.ByRule[1].Underpowered, "25 < 30 must be flagged underpowered")
	assert.Equal(t, 0.0, rep.ByRule[1].FNRWilsonLo)
	assert.Greater(t, rep.ByRule[1].FNRWilsonHi, 0.0)

	// Human-readable report includes all key signals.
	text := FormatCandidateAuditReport(rep)
	assert.Contains(t, text, "surviving precision")
	assert.Contains(t, text, "IPW end-to-end recall")
	assert.Contains(t, text, "disjoint_resource")
	assert.Contains(t, text, "[UNDERPOWERED]")
}

func TestEvaluateCandidateAudit_ValidationErrors(t *testing.T) {
	t.Run("rejects duplicate reversed pair", func(t *testing.T) {
		_, err := EvaluateCandidateAudit([]CandidateAuditObservation{
			{DecisionAID: "a", DecisionBID: "b", Stratum: StratumSurviving, InclusionProb: 1},
			{DecisionAID: "b", DecisionBID: "a", Stratum: StratumSurviving, InclusionProb: 1},
		}, CandidateAuditOptions{})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "duplicate")
	})

	t.Run("rejects suppressed observation without filter_rule", func(t *testing.T) {
		_, err := EvaluateCandidateAudit([]CandidateAuditObservation{
			{DecisionAID: "a", DecisionBID: "b", Stratum: StratumSuppressed, InclusionProb: 0.05},
		}, CandidateAuditOptions{})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "filter_rule")
	})

	t.Run("rejects locked-blind split without ReleaseCandidate", func(t *testing.T) {
		_, err := EvaluateCandidateAudit([]CandidateAuditObservation{
			{DecisionAID: "a", DecisionBID: "b", Stratum: StratumSurviving, InclusionProb: 1, Split: SplitLockedBlind},
		}, CandidateAuditOptions{Split: SplitLockedBlind, ReleaseCandidate: false})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "locked")
	})

	t.Run("rejects invalid inclusion_prob", func(t *testing.T) {
		_, err := EvaluateCandidateAudit([]CandidateAuditObservation{
			{DecisionAID: "a", DecisionBID: "b", Stratum: StratumSuppressed, FilterRule: "workflow", InclusionProb: 1.5},
		}, CandidateAuditOptions{})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "inclusion_prob")
	})
}

func TestComputeCohensKappa(t *testing.T) {
	// 200-pair confusion table: a=28, b=7, c=8, d=157 => po=185/200=0.925,
	// p1A=35/200=0.175, p1B=36/200=0.18, pe=0.175*0.18 + 0.825*0.82 = 0.708,
	// kappa = (0.925 - 0.708) / (1 - 0.708) ≈ 0.743.
	var rA, rB []bool
	appendPairs := func(n int, a, b bool) {
		for range n {
			rA = append(rA, a)
			rB = append(rB, b)
		}
	}
	appendPairs(28, true, true)
	appendPairs(7, true, false)
	appendPairs(8, false, true)
	appendPairs(157, false, false)

	res, err := ComputeCohensKappa(rA, rB)
	require.NoError(t, err)
	assert.Equal(t, 200, res.N)
	assert.InDelta(t, 0.925, res.ObservedAgree, 1e-9)
	assert.InDelta(t, 0.708, res.ChanceAgree, 1e-9)
	assert.InDelta(t, (0.925-0.708)/(1-0.708), res.Kappa, 1e-9)
	assert.Greater(t, res.StandardError, 0.0)
	assert.Less(t, res.ConfidenceLo95, res.Kappa)
	assert.Greater(t, res.ConfidenceHi95, res.Kappa)
	assert.False(t, math.IsNaN(res.Kappa))

	// Rejects zero-variance ratings cleanly.
	_, err = ComputeCohensKappa([]bool{false, false}, []bool{false, false})
	require.Error(t, err)
}

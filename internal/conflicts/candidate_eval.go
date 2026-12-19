package conflicts

import (
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"math"
	"sort"
	"strings"
)

// GoldSplit identifies a mutually exclusive partition of candidate pairs so
// prompt/rule iteration ("dev"), threshold/cascade tuning ("validation"), and
// release-candidate evaluation ("locked-blind") do not leak into each other.
type GoldSplit string

const (
	SplitDev         GoldSplit = "dev"
	SplitValidation  GoldSplit = "validation"
	SplitLockedBlind GoldSplit = "locked-blind"
	SplitAll         GoldSplit = "all"
)

// CandidateStratum records whether a candidate pair survived the pre-LLM
// structural filters or was dropped and captured by deterministic suppression
// sampling (see migration 111, suppressed_pair_samples).
type CandidateStratum string

const (
	StratumSurviving  CandidateStratum = "surviving"
	StratumSuppressed CandidateStratum = "suppressed"
)

// CanonicalPairKey returns decision IDs in canonical ascending order so (a, b)
// and (b, a) always map to the same candidate-pair key and split bucket.
func CanonicalPairKey(idA, idB string) (string, string) {
	a := strings.TrimSpace(idA)
	b := strings.TrimSpace(idB)
	if a > b {
		return b, a
	}
	return a, b
}

// ParseGoldSplit validates a CLI or serialized split name.
func ParseGoldSplit(raw string) (GoldSplit, error) {
	switch GoldSplit(strings.ToLower(strings.TrimSpace(raw))) {
	case "", SplitAll:
		return SplitAll, nil
	case SplitDev:
		return SplitDev, nil
	case SplitValidation:
		return SplitValidation, nil
	case SplitLockedBlind:
		return SplitLockedBlind, nil
	default:
		return "", fmt.Errorf("unknown split %q (want dev, validation, locked-blind, or all)", raw)
	}
}

// ValidateSplitAccess enforces the three-way holdout lock: evaluating the
// locked-blind split requires an explicit release-candidate acknowledgement so
// prompt iteration never silently burns the blind holdout.
func ValidateSplitAccess(split GoldSplit, releaseCandidate bool) error {
	if split == SplitLockedBlind && !releaseCandidate {
		return fmt.Errorf("split %q is locked to prevent holdout leakage; pass --release-candidate explicitly on release candidates only", SplitLockedBlind)
	}
	return nil
}

// AssignGoldSplit deterministically assigns a canonical candidate pair to
// dev (60%), validation (20%), or locked-blind (20%) via SHA-256. Because the
// assignment depends only on the sorted pair IDs, existing pairs never migrate
// across splits as the corpus grows.
func AssignGoldSplit(idA, idB string) GoldSplit {
	a, b := CanonicalPairKey(idA, idB)
	sum := sha256.Sum256([]byte("akashi-gold-split-v1|" + a + "|" + b))
	bucket := binary.BigEndian.Uint64(sum[:8]) % 100
	switch {
	case bucket < 60:
		return SplitDev
	case bucket < 80:
		return SplitValidation
	default:
		return SplitLockedBlind
	}
}

// CandidateAuditObservation is one blind-labeled candidate pair keyed on its
// canonical decision-pair IDs rather than a post-filter conflict row.
type CandidateAuditObservation struct {
	DecisionAID            string           `json:"decision_a_id"`
	DecisionBID            string           `json:"decision_b_id"`
	Stratum                CandidateStratum `json:"stratum"`
	InclusionProb          float64          `json:"inclusion_prob"`
	FilterRule             string           `json:"filter_rule,omitempty"`
	Split                  GoldSplit        `json:"split,omitempty"`
	ExpectedContradiction  bool             `json:"expected_contradiction"`
	PredictedContradiction bool             `json:"predicted_contradiction"`
}

// CandidateAuditOptions controls bootstrap uncertainty estimation and minimum
// sample thresholds for per-rule suppression auditing.
type CandidateAuditOptions struct {
	// BootstrapSamples is the number of stratified bootstrap resamples used for
	// IPW recall/prevalence 95% confidence intervals (default: 2000).
	BootstrapSamples int
	// Seed makes bootstrap CIs reproducible across runs (default: 0x616b61736869).
	Seed uint64
	// MinRuleSample flags structural filter rules with fewer than this many
	// labeled suppressed samples as underpowered (default: 30).
	MinRuleSample int
	// Split restricts evaluation to one partition ("all" evaluates every pair).
	Split GoldSplit
	// ReleaseCandidate unlocks SplitLockedBlind evaluation.
	ReleaseCandidate bool
}

// RuleSuppressionStats summarizes empirical false-negative audit results for a
// single pre-LLM structural suppressor rule.
type RuleSuppressionStats struct {
	Rule                     string  `json:"rule"`
	SampledLabeled           int     `json:"sampled_labeled"`
	SuppressedContradictions int     `json:"suppressed_contradictions"`
	EstimatedMissed          float64 `json:"estimated_missed"`
	FalseNegativeRate        float64 `json:"false_negative_rate"`
	FNRWilsonLo              float64 `json:"fnr_wilson_lo"`
	FNRWilsonHi              float64 `json:"fnr_wilson_hi"`
	Underpowered             bool    `json:"underpowered"`
}

// CandidateAuditReport is the output of EvaluateCandidateAudit. It separates
// surviving-queue precision (exact Wilson 95% CI) from end-to-end IPW recall
// (combining surviving pairs at w=1 with suppressed samples at w=1/p via
// Horvitz-Thompson weighting and stratified bootstrap 95% CIs).
type CandidateAuditReport struct {
	Split                GoldSplit              `json:"split"`
	TotalObservations    int                    `json:"total_observations"`
	SurvivingCount       int                    `json:"surviving_count"`
	SuppressedCount      int                    `json:"suppressed_count"`
	TotalWeight          float64                `json:"total_weight"`
	EffectiveSampleSize  float64                `json:"effective_sample_size"`
	SurvivingTP          int                    `json:"surviving_tp"`
	SurvivingFP          int                    `json:"surviving_fp"`
	SurvivingFN          int                    `json:"surviving_fn"`
	SurvivingTN          int                    `json:"surviving_tn"`
	WeightedTP           float64                `json:"weighted_tp"`
	WeightedFP           float64                `json:"weighted_fp"`
	WeightedFNSurviving  float64                `json:"weighted_fn_surviving"`
	WeightedFNSuppressed float64                `json:"weighted_fn_suppressed"`
	WeightedTN           float64                `json:"weighted_tn"`
	PrecisionMeasurable  bool                   `json:"precision_measurable"`
	Precision            float64                `json:"precision"`
	PrecisionWilsonLo    float64                `json:"precision_wilson_lo"`
	PrecisionWilsonHi    float64                `json:"precision_wilson_hi"`
	NaiveRecall          float64                `json:"naive_recall"`
	IPWRecallMeasurable  bool                   `json:"ipw_recall_measurable"`
	IPWRecall            float64                `json:"ipw_recall"`
	IPWRecallBootLo      float64                `json:"ipw_recall_boot_lo"`
	IPWRecallBootHi      float64                `json:"ipw_recall_boot_hi"`
	IPWPrevalence        float64                `json:"ipw_prevalence"`
	IPWPrevalenceBootLo  float64                `json:"ipw_prevalence_boot_lo"`
	IPWPrevalenceBootHi  float64                `json:"ipw_prevalence_boot_hi"`
	ByRule               []RuleSuppressionStats `json:"by_rule,omitempty"`
	SplitCounts          map[GoldSplit]int      `json:"split_counts"`
}

const (
	defaultBootstrapSamples = 2000
	defaultBootstrapSeed    = 0x616b61736869 // "akashi"
	defaultMinRuleSample    = 30
	wilsonZ95               = 1.959963984540054
)

// EvaluateCandidateAudit computes unbiased end-to-end recall, surviving-queue
// precision with Wilson 95% CIs, IPW prevalence, effective sample size, and
// per-rule suppression false-negative rates over candidate-pair-keyed labels.
func EvaluateCandidateAudit(obs []CandidateAuditObservation, opts CandidateAuditOptions) (CandidateAuditReport, error) {
	split := opts.Split
	if split == "" {
		split = SplitAll
	}
	parsedSplit, err := ParseGoldSplit(string(split))
	if err != nil {
		return CandidateAuditReport{}, err
	}
	if err := ValidateSplitAccess(parsedSplit, opts.ReleaseCandidate); err != nil {
		return CandidateAuditReport{}, err
	}
	if opts.BootstrapSamples <= 0 {
		opts.BootstrapSamples = defaultBootstrapSamples
	}
	if opts.Seed == 0 {
		opts.Seed = defaultBootstrapSeed
	}
	if opts.MinRuleSample <= 0 {
		opts.MinRuleSample = defaultMinRuleSample
	}

	seen := make(map[string]struct{}, len(obs))
	splitCounts := map[GoldSplit]int{
		SplitDev:         0,
		SplitValidation:  0,
		SplitLockedBlind: 0,
	}

	type weightedObs struct {
		obs    CandidateAuditObservation
		weight float64
	}
	var surviving, suppressed []weightedObs

	for i, raw := range obs {
		a, b := CanonicalPairKey(raw.DecisionAID, raw.DecisionBID)
		if a == "" || b == "" {
			return CandidateAuditReport{}, fmt.Errorf("candidate audit: observation %d missing decision_a_id or decision_b_id", i)
		}
		if a == b {
			return CandidateAuditReport{}, fmt.Errorf("candidate audit: observation %d self-pair %q", i, a)
		}
		pairKey := a + "|" + b
		if _, dup := seen[pairKey]; dup {
			return CandidateAuditReport{}, fmt.Errorf("candidate audit: duplicate candidate pair (%s, %s)", a, b)
		}
		seen[pairKey] = struct{}{}

		o := raw
		o.DecisionAID, o.DecisionBID = a, b
		if o.Split == "" {
			o.Split = AssignGoldSplit(a, b)
		} else {
			sp, spErr := ParseGoldSplit(string(o.Split))
			if spErr != nil || sp == SplitAll {
				return CandidateAuditReport{}, fmt.Errorf("candidate audit: observation %d invalid split %q", i, o.Split)
			}
			o.Split = sp
		}
		splitCounts[o.Split]++

		if parsedSplit != SplitAll && o.Split != parsedSplit {
			continue
		}

		if o.Stratum == "" {
			o.Stratum = StratumSurviving
		}
		switch o.Stratum {
		case StratumSurviving:
			if o.InclusionProb == 0 {
				o.InclusionProb = 1.0
			}
		case StratumSuppressed:
			// Suppressed pairs were dropped before the review queue and
			// therefore can never be predicted positive.
			o.PredictedContradiction = false
			if strings.TrimSpace(o.FilterRule) == "" {
				return CandidateAuditReport{}, fmt.Errorf("candidate audit: suppressed pair (%s, %s) missing filter_rule", a, b)
			}
		default:
			return CandidateAuditReport{}, fmt.Errorf("candidate audit: observation %d unknown stratum %q", i, o.Stratum)
		}
		if math.IsNaN(o.InclusionProb) || math.IsInf(o.InclusionProb, 0) || o.InclusionProb <= 0 || o.InclusionProb > 1 {
			return CandidateAuditReport{}, fmt.Errorf("candidate audit: pair (%s, %s) invalid inclusion_prob %v (must be in (0, 1])", a, b, o.InclusionProb)
		}

		wo := weightedObs{obs: o, weight: 1.0 / o.InclusionProb}
		if o.Stratum == StratumSurviving {
			surviving = append(surviving, wo)
		} else {
			suppressed = append(suppressed, wo)
		}
	}

	report := CandidateAuditReport{
		Split:             parsedSplit,
		SurvivingCount:    len(surviving),
		SuppressedCount:   len(suppressed),
		TotalObservations: len(surviving) + len(suppressed),
		SplitCounts:       splitCounts,
	}
	if report.TotalObservations == 0 {
		return report, nil
	}

	var sumW, sumW2 float64
	for _, wo := range surviving {
		w := wo.weight
		sumW += w
		sumW2 += w * w
		switch {
		case wo.obs.ExpectedContradiction && wo.obs.PredictedContradiction:
			report.SurvivingTP++
			report.WeightedTP += w
		case !wo.obs.ExpectedContradiction && wo.obs.PredictedContradiction:
			report.SurvivingFP++
			report.WeightedFP += w
		case wo.obs.ExpectedContradiction && !wo.obs.PredictedContradiction:
			report.SurvivingFN++
			report.WeightedFNSurviving += w
		default:
			report.SurvivingTN++
			report.WeightedTN += w
		}
	}

	type ruleAcc struct {
		sampled int
		missed  int
		estMiss float64
	}
	byRule := make(map[string]*ruleAcc)
	for _, wo := range suppressed {
		w := wo.weight
		sumW += w
		sumW2 += w * w
		rule := strings.TrimSpace(wo.obs.FilterRule)
		acc := byRule[rule]
		if acc == nil {
			acc = &ruleAcc{}
			byRule[rule] = acc
		}
		acc.sampled++
		if wo.obs.ExpectedContradiction {
			acc.missed++
			acc.estMiss += w
			report.WeightedFNSuppressed += w
		} else {
			report.WeightedTN += w
		}
	}

	report.TotalWeight = sumW
	if sumW2 > 0 {
		report.EffectiveSampleSize = (sumW * sumW) / sumW2
	}

	if flagged := report.SurvivingTP + report.SurvivingFP; flagged > 0 {
		report.PrecisionMeasurable = true
		report.Precision = float64(report.SurvivingTP) / float64(flagged)
		if lo, hi, wErr := WilsonInterval(report.SurvivingTP, flagged, wilsonZ95); wErr == nil {
			report.PrecisionWilsonLo, report.PrecisionWilsonHi = lo, hi
		}
	}

	if survPos := report.SurvivingTP + report.SurvivingFN; survPos > 0 {
		report.NaiveRecall = float64(report.SurvivingTP) / float64(survPos)
	}

	totalWeightedPos := report.WeightedTP + report.WeightedFNSurviving + report.WeightedFNSuppressed
	if totalWeightedPos > 0 {
		report.IPWRecallMeasurable = true
		report.IPWRecall = report.WeightedTP / totalWeightedPos
	}
	if sumW > 0 {
		report.IPWPrevalence = totalWeightedPos / sumW
	}

	// Stratified bootstrap preserving stratum sizes (surviving and suppressed
	// resampled independently with replacement) for unbiased IPW 95% CIs.
	rng := newSplitMix64(opts.Seed)
	bootRecalls := make([]float64, 0, opts.BootstrapSamples)
	bootPrevs := make([]float64, 0, opts.BootstrapSamples)
	for range opts.BootstrapSamples {
		var bTP, bFNSurv, bFNSupp, bW float64
		for range len(surviving) {
			wo := surviving[rng.intn(len(surviving))]
			bW += wo.weight
			if wo.obs.ExpectedContradiction {
				if wo.obs.PredictedContradiction {
					bTP += wo.weight
				} else {
					bFNSurv += wo.weight
				}
			}
		}
		for range len(suppressed) {
			wo := suppressed[rng.intn(len(suppressed))]
			bW += wo.weight
			if wo.obs.ExpectedContradiction {
				bFNSupp += wo.weight
			}
		}
		bPos := bTP + bFNSurv + bFNSupp
		if bPos > 0 {
			bootRecalls = append(bootRecalls, bTP/bPos)
		}
		if bW > 0 {
			bootPrevs = append(bootPrevs, bPos/bW)
		}
	}
	if report.IPWRecallMeasurable && len(bootRecalls) > 0 {
		report.IPWRecallBootLo, report.IPWRecallBootHi = percentileInterval95(bootRecalls)
	}
	if len(bootPrevs) > 0 {
		report.IPWPrevalenceBootLo, report.IPWPrevalenceBootHi = percentileInterval95(bootPrevs)
	}

	ruleNames := make([]string, 0, len(byRule))
	for r := range byRule {
		ruleNames = append(ruleNames, r)
	}
	sort.Strings(ruleNames)
	for _, r := range ruleNames {
		acc := byRule[r]
		fnr := float64(acc.missed) / float64(acc.sampled)
		lo, hi, _ := WilsonInterval(acc.missed, acc.sampled, wilsonZ95)
		report.ByRule = append(report.ByRule, RuleSuppressionStats{
			Rule:                     r,
			SampledLabeled:           acc.sampled,
			SuppressedContradictions: acc.missed,
			EstimatedMissed:          acc.estMiss,
			FalseNegativeRate:        fnr,
			FNRWilsonLo:              lo,
			FNRWilsonHi:              hi,
			Underpowered:             acc.sampled < opts.MinRuleSample,
		})
	}

	return report, nil
}

// KappaResult summarizes binary inter-rater agreement (Cohen's kappa) with an
// asymptotic 95% confidence interval for tracking the label-noise ceiling.
type KappaResult struct {
	N              int     `json:"n"`
	ObservedAgree  float64 `json:"observed_agreement"`
	ChanceAgree    float64 `json:"chance_agreement"`
	Kappa          float64 `json:"kappa"`
	StandardError  float64 `json:"standard_error"`
	ConfidenceLo95 float64 `json:"confidence_lo_95"`
	ConfidenceHi95 float64 `json:"confidence_hi_95"`
}

// ComputeCohensKappa computes Cohen's kappa and its Fleiss-Cohen-Everitt
// asymptotic 95% CI on paired binary ratings (e.g. contradiction vs rest).
func ComputeCohensKappa(raterA, raterB []bool) (KappaResult, error) {
	if len(raterA) == 0 || len(raterA) != len(raterB) {
		return KappaResult{}, fmt.Errorf("cohen's kappa requires non-empty equal-length rating slices (got %d and %d)", len(raterA), len(raterB))
	}
	var a, b, c, d float64
	for i := range raterA {
		switch {
		case raterA[i] && raterB[i]:
			a++
		case raterA[i] && !raterB[i]:
			b++
		case !raterA[i] && raterB[i]:
			c++
		default:
			d++
		}
	}
	n := float64(len(raterA))
	po := (a + d) / n
	p1A := (a + b) / n
	p1B := (a + c) / n
	p0A := (c + d) / n
	p0B := (b + d) / n
	pe := p1A*p1B + p0A*p0B
	if 1-pe <= 1e-12 {
		return KappaResult{}, fmt.Errorf("cohen's kappa undefined: chance agreement is 1.0 (zero rating variance)")
	}
	kappa := (po - pe) / (1 - pe)
	se := math.Sqrt(po * (1 - po) / (n * (1 - pe) * (1 - pe)))
	lo := math.Max(-1, kappa-wilsonZ95*se)
	hi := math.Min(1, kappa+wilsonZ95*se)
	return KappaResult{
		N:              len(raterA),
		ObservedAgree:  po,
		ChanceAgree:    pe,
		Kappa:          kappa,
		StandardError:  se,
		ConfidenceLo95: lo,
		ConfidenceHi95: hi,
	}, nil
}

// WilsonInterval returns the Wilson score interval for k successes in n trials
// at the given z. Wilson rather than the normal approximation because the rates
// here sit near zero, where the normal interval runs below it and stops meaning
// anything.
//
// The interval is exact at the boundaries: k=0 gives a lower bound of exactly 0
// and k=n an upper bound of exactly 1, which is the behaviour the boundary
// tests pin.
func WilsonInterval(k, n int, z float64) (lo, hi float64, err error) {
	if n <= 0 {
		return 0, 0, fmt.Errorf("wilson interval needs at least one trial, got n=%d", n)
	}
	if k < 0 || k > n {
		return 0, 0, fmt.Errorf("wilson interval needs 0 <= k <= n, got k=%d n=%d", k, n)
	}
	if z <= 0 {
		return 0, 0, fmt.Errorf("wilson interval needs a positive z, got %v", z)
	}
	fn := float64(n)
	p := float64(k) / fn
	z2 := z * z
	denom := 1 + z2/fn
	center := (p + z2/(2*fn)) / denom
	half := z / denom * math.Sqrt(p*(1-p)/fn+z2/(4*fn*fn))
	lo = math.Max(0, center-half)
	hi = math.Min(1, center+half)
	if k == 0 {
		lo = 0
	}
	if k == n {
		hi = 1
	}
	return lo, hi, nil
}

// FormatCandidateAuditReport renders a human-readable candidate-level IPW audit
// report with explicit Wilson and bootstrap 95% confidence intervals.
func FormatCandidateAuditReport(r CandidateAuditReport) string {
	var b strings.Builder
	fmt.Fprintf(&b, "\n=== candidate-level IPW audit (split=%s, n=%d: %d surviving, %d suppressed) ===\n",
		r.Split, r.TotalObservations, r.SurvivingCount, r.SuppressedCount)
	fmt.Fprintf(&b, "splits in corpus       : dev=%d  validation=%d  locked-blind=%d\n",
		r.SplitCounts[SplitDev], r.SplitCounts[SplitValidation], r.SplitCounts[SplitLockedBlind])
	fmt.Fprintf(&b, "IPW total weight       : %.1f  (effective sample size n_eff=%.1f)\n",
		r.TotalWeight, r.EffectiveSampleSize)
	if r.PrecisionMeasurable {
		fmt.Fprintf(&b, "surviving precision    : %.1f%%  (95%% Wilson CI %.1f%%-%.1f%%, TP=%d FP=%d)\n",
			r.Precision*100, r.PrecisionWilsonLo*100, r.PrecisionWilsonHi*100, r.SurvivingTP, r.SurvivingFP)
	} else {
		fmt.Fprintf(&b, "surviving precision    : unavailable (no flagged pairs)\n")
	}
	if r.IPWRecallMeasurable {
		fmt.Fprintf(&b, "IPW end-to-end recall  : %.1f%%  (95%% bootstrap CI %.1f%%-%.1f%%; naive post-filter recall %.1f%%)\n",
			r.IPWRecall*100, r.IPWRecallBootLo*100, r.IPWRecallBootHi*100, r.NaiveRecall*100)
		fmt.Fprintf(&b, "  weighted positives   : TP=%.1f  FN_surviving=%.1f  FN_suppressed=%.1f\n",
			r.WeightedTP, r.WeightedFNSurviving, r.WeightedFNSuppressed)
	} else {
		fmt.Fprintf(&b, "IPW end-to-end recall  : unavailable (no positive pairs in split)\n")
	}
	fmt.Fprintf(&b, "IPW prevalence (pi)    : %.2f%%  (95%% bootstrap CI %.2f%%-%.2f%%)\n",
		r.IPWPrevalence*100, r.IPWPrevalenceBootLo*100, r.IPWPrevalenceBootHi*100)

	if len(r.ByRule) > 0 {
		fmt.Fprintln(&b, "\nper-rule suppression false-negative audit:")
		for _, rs := range r.ByRule {
			flag := ""
			if rs.Underpowered {
				flag = "  [UNDERPOWERED]"
			}
			fmt.Fprintf(&b, "  %-28s n=%-4d missed=%-3d est_missed=%5.1f  FNR=%5.1f%% (95%% Wilson %.1f%%-%.1f%%)%s\n",
				rs.Rule, rs.SampledLabeled, rs.SuppressedContradictions, rs.EstimatedMissed,
				rs.FalseNegativeRate*100, rs.FNRWilsonLo*100, rs.FNRWilsonHi*100, flag)
		}
	}
	return b.String()
}

func percentileInterval95(samples []float64) (float64, float64) {
	sort.Float64s(samples)
	n := len(samples)
	loIdx := int(math.Floor(0.025 * float64(n-1)))
	hiIdx := int(math.Ceil(0.975 * float64(n-1)))
	return samples[loIdx], samples[hiIdx]
}

// splitMix64 is a fast, deterministic PRNG for reproducible bootstrap CIs.
type splitMix64 struct {
	state uint64
}

func newSplitMix64(seed uint64) *splitMix64 {
	return &splitMix64{state: seed}
}

func (s *splitMix64) next() uint64 {
	s.state += 0x9e3779b97f4a7c15
	z := s.state
	z = (z ^ (z >> 30)) * 0xbf58476d1ce4e5b9
	z = (z ^ (z >> 27)) * 0x94d049bb133111eb
	return z ^ (z >> 31)
}

func (s *splitMix64) intn(n int) int {
	//nolint:gosec // n > 0 is guaranteed by caller slice length; modulo stays within int range.
	return int(s.next() % uint64(n))
}

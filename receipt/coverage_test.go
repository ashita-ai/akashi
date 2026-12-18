package receipt_test

import (
	"bytes"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/ashita-ai/akashi/receipt"
)

func TestCoverageUsesExecutorInventory(t *testing.T) {
	p, plan, trail := readExample(t)
	at := time.Unix(trail.ObservedAt, 0)
	other := plan
	other.RequestID = uuid.New()
	for _, tc := range []struct {
		name      string
		inventory []receipt.Plan
		trails    []receipt.Trail
		counts    map[string]int
		unmatched int
	}{
		{"matched", []receipt.Plan{plan}, []receipt.Trail{trail}, map[string]int{"matched": 1}, 0},
		{"missing", []receipt.Plan{plan, other}, []receipt.Trail{trail}, map[string]int{"matched": 1, "missing": 1}, 0},
		{"unrelated", []receipt.Plan{other}, []receipt.Trail{trail}, map[string]int{"missing": 1}, 1},
		{"duplicate reports", []receipt.Plan{plan}, []receipt.Trail{trail, trail}, map[string]int{"duplicate_trail": 1}, 0},
		{"duplicate operations", []receipt.Plan{plan, plan}, []receipt.Trail{trail}, map[string]int{"duplicate_request": 2}, 0},
		{"no reports", []receipt.Plan{plan}, nil, map[string]int{"missing": 1}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			report, err := receipt.Reconcile(p, tc.inventory, tc.trails, at)
			require.NoError(t, err)
			require.Equal(t, len(tc.inventory), report.Operations)
			require.Equal(t, len(tc.trails), report.Trails)
			require.Equal(t, tc.counts, report.Counts)
			require.Equal(t, tc.unmatched, report.UnmatchedTrails)
			require.Len(t, report.Exceptions, len(tc.inventory)-report.Counts["matched"])
		})
	}
	_, err := receipt.Reconcile(p, nil, nil, at)
	require.Error(t, err)
	other.Scope.OrgID = uuid.New()
	_, err = receipt.Reconcile(p, []receipt.Plan{other}, nil, at)
	require.Error(t, err)
	other = plan
	other.OperationSHA256 = receipt.Digest([]byte("different action"))
	report, err := receipt.Reconcile(p, []receipt.Plan{other}, []receipt.Trail{trail}, at)
	require.NoError(t, err)
	require.Equal(t, 1, report.Counts["unverified"])
}

func TestCoverageReportsDisagreementAndFailure(t *testing.T) {
	f := scenario(t)
	check := func(reason string) {
		t.Helper()
		report, err := receipt.Reconcile(f.policy, []receipt.Plan{f.plan}, []receipt.Trail{f.trail}, now.Add(time.Hour))
		require.NoError(t, err)
		require.Equal(t, map[string]int{reason: 1}, report.Counts)
		require.Len(t, report.Exceptions, 1)
		require.Equal(t, f.plan.RequestID, report.Exceptions[0].RequestID)
	}
	check("no_expectation")
	f.plan.ExpectedObservationSHA256 = receipt.Digest([]byte("another outcome"))
	f.sign(t, now.Unix(), now.Unix()+60, now.Unix()+1, now.Unix()+2)
	check("different_observation")
	e := f.trail.Execution
	failed, err := receipt.Record(e.Grant, e.ExecutedAt, "failed", e.OutputSHA256, f.keys[2])
	require.NoError(t, err)
	f.trail, err = receipt.Observe(failed, e.ExecutedAt, f.plan.ExpectedObservationSHA256, f.keys[3])
	require.NoError(t, err)
	check("reported_failure")
	f.trail.Signature = nil
	check("unverified")
}

// Each inventory row must survive reconciliation. Permuting the reports
// must never select a more favorable version of a duplicated statement.
func FuzzReceiptCoverage(f *testing.F) {
	p, plan, valid := readExample(f)
	at := time.Unix(valid.ObservedAt, 0)
	f.Add([]byte{0, 1, 2}, []byte{0, 1, 2, 3})
	f.Add([]byte{0, 0, 1}, []byte{0, 1, 1})
	f.Add([]byte{0, 1, 2}, []byte{})
	f.Fuzz(func(t *testing.T, requests, submissions []byte) {
		if len(requests) == 0 || len(requests) > 64 || len(submissions) > 64 {
			return
		}
		plans := make([]receipt.Plan, len(requests))
		for i, r := range requests {
			plans[i] = plan
			plans[i].RequestID[0] ^= r
		}
		trails := make([]receipt.Trail, len(submissions))
		for i, r := range submissions {
			trails[i] = valid
			trails[i].Execution.Grant.Intent.Plan.RequestID[0] ^= r
		}
		// Only ID zero keeps the signed bytes intact. All other unique
		// submissions must be counted as unverified.
		counts := map[string]int{}
		for _, id := range requests {
			key := []byte{id}
			switch {
			case bytes.Count(requests, key) > 1:
				counts["duplicate_request"]++
			case !bytes.Contains(submissions, key):
				counts["missing"]++
			case bytes.Count(submissions, key) > 1:
				counts["duplicate_trail"]++
			case id == 0:
				counts["matched"]++
			default:
				counts["unverified"]++
			}
		}
		extra := 0
		for _, id := range submissions {
			if !bytes.Contains(requests, []byte{id}) {
				extra++
			}
		}
		report, err := receipt.Reconcile(p, plans, trails, at)
		require.NoError(t, err)
		require.Equal(t, counts, report.Counts)
		require.Equal(t, extra, report.UnmatchedTrails)
		require.Equal(t, len(requests), len(report.Exceptions)+report.Counts["matched"])
		slices.Reverse(trails)
		reversed, err := receipt.Reconcile(p, plans, trails, at)
		require.NoError(t, err)
		require.Equal(t, report, reversed)
	})
}

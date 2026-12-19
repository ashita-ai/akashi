package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/ashita-ai/akashi/internal/conflicts"
)

func TestRunCandidateAuditMode_JSONLAndSplitLock(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "audit.jsonl")

	lines := []string{
		`{"decision_a_id":"d-01","decision_b_id":"d-02","stratum":"surviving","inclusion_prob":1.0,"split":"dev","expected_contradiction":true,"predicted_contradiction":true}`,
		`{"decision_a_id":"d-03","decision_b_id":"d-04","stratum":"surviving","inclusion_prob":1.0,"split":"dev","expected_contradiction":false,"predicted_contradiction":true}`,
		`{"decision_a_id":"d-05","decision_b_id":"d-06","stratum":"suppressed","inclusion_prob":0.05,"filter_rule":"disjoint_resource","split":"dev","expected_contradiction":true}`,
		`{"decision_a_id":"d-07","decision_b_id":"d-08","stratum":"surviving","inclusion_prob":1.0,"split":"locked-blind","expected_contradiction":true,"predicted_contradiction":true}`,
	}
	require.NoError(t, os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600))

	t.Run("dev split succeeds and prints IPW report", func(t *testing.T) {
		var code int
		out := captureStdout(t, func() {
			code = runCandidateAuditMode(context.Background(), path, conflicts.SplitDev, false, 0.05, false)
		})
		assert.Equal(t, 0, code)
		assert.Contains(t, out, "candidate-level IPW audit (split=dev, n=3: 2 surviving, 1 suppressed)")
		assert.Contains(t, out, "surviving precision")
		assert.Contains(t, out, "IPW end-to-end recall")
		assert.Contains(t, out, "disjoint_resource")
	})

	t.Run("locked-blind split blocked without release-candidate flag", func(t *testing.T) {
		code := runCandidateAuditMode(context.Background(), path, conflicts.SplitLockedBlind, false, 0.05, false)
		assert.Equal(t, 1, code)
	})

	t.Run("locked-blind split allowed with release-candidate flag", func(t *testing.T) {
		var code int
		out := captureStdout(t, func() {
			code = runCandidateAuditMode(context.Background(), path, conflicts.SplitLockedBlind, true, 0.05, false)
		})
		assert.Equal(t, 0, code)
		assert.Contains(t, out, "split=locked-blind, n=1: 1 surviving, 0 suppressed")
	})
}

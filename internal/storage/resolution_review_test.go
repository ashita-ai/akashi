//go:build !lite

package storage

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestReviewedSynthesisContext(t *testing.T) {
	for _, project := range []string{"current", ""} {
		ctx := map[string]any{
			"client":  map[string]any{"project": "old-client", "tool": "editor"},
			"server":  map[string]any{"repo": "old-server", "model": "model"},
			"project": "old", "repo": "older",
		}
		params := CreateTraceParams{AgentContext: ctx}
		plan := reviewPlan{project: project}
		plan.applySynthesisProject(&params)
		server := map[string]any{"model": "model"}
		if project != "" {
			server["project"] = project
			require.Equal(t, &project, params.Decision.Project)
		} else {
			require.Nil(t, params.Decision.Project)
		}
		require.Equal(t, map[string]any{
			"client": map[string]any{"tool": "editor"}, "server": server,
		}, params.AgentContext)
		require.Equal(t, "old-client", ctx["client"].(map[string]any)["project"])
		require.Equal(t, "old-server", ctx["server"].(map[string]any)["repo"])
	}
}

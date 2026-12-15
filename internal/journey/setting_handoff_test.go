package journey

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// The optional directory lets the Python host example consume the exact
// check replies from this run. Never load data from a configured server.
var handoffDirectory = flag.String("handoff-dir", "", "save synthetic setting checks for the Python host example")

func TestLiteSettingHandoff(t *testing.T) {
	for _, winner := range []int{17, 43} {
		t.Run(fmt.Sprint(winner), func(t *testing.T) {
			ctx := t.Context()
			path := filepath.Join(t.TempDir(), "handoff.db")
			db, svc, call := openLiteJourney(t, path)
			defer func() { db.Close(ctx) }()
			require.NoError(t, db.EnsureDefaultOrg(ctx))
			ids := make(map[int]uuid.UUID)
			for _, value := range []int{17, 43} {
				var receipt struct {
					ID uuid.UUID `json:"decision_id"`
				}
				raw := call(ctx, "akashi_trace", map[string]any{
					"repo_url":      "https://example.invalid/team/configstore.git",
					"decision_type": "architecture", "confidence": 0.9,
					"outcome":  fmt.Sprintf("Cache draft previews for %d minutes.", value),
					"bindings": fmt.Sprintf(`[{"parameter":"preview.minutes","value":"%d"}]`, value),
				})
				require.NoError(t, svc.DrainAsync(ctx))
				require.NoError(t, json.Unmarshal([]byte(raw), &receipt))
				require.NotEqual(t, uuid.Nil, receipt.ID)
				ids[value] = receipt.ID
			}
			var replies []json.RawMessage
			check := func(eligible bool) {
				t.Helper()
				raw := call(ctx, "akashi_check", map[string]any{"project": "configstore", "query": "preview.minutes", "limit": 2})
				var result struct {
					Hint         *uuid.UUID `json:"precedent_ref_hint"`
					ActionNeeded *bool      `json:"action_needed"`
				}
				require.NoError(t, json.Unmarshal([]byte(raw), &result))
				require.NotNil(t, result.ActionNeeded)
				require.Equal(t, !eligible, *result.ActionNeeded)
				if eligible {
					require.NotNil(t, result.Hint)
					require.Equal(t, ids[winner], *result.Hint)
				} else {
					require.Nil(t, result.Hint)
				}
				replies = append(replies, json.RawMessage(raw))
			}
			check(false)
			var page struct {
				Pairs []struct {
					ID uuid.UUID `json:"conflict_id"`
				} `json:"conflicts"`
			}
			raw := call(ctx, "akashi_conflicts", map[string]any{"status": "open", "project": "configstore"})
			require.NoError(t, json.Unmarshal([]byte(raw), &page))
			require.Len(t, page.Pairs, 1)
			call(ctx, "akashi_resolve", map[string]any{"conflict_id": page.Pairs[0].ID.String(),
				"status": "resolved", "winning_decision_id": ids[winner].String(), "resolution_note": "Reviewed the preview duration."})
			require.NoError(t, svc.DrainAsync(ctx))
			db.Close(ctx)
			db, svc, call = openLiteJourney(t, path)
			check(true)
			for _, verdict := range []string{"incorrect", "correct"} {
				call(ctx, "akashi_assess", map[string]any{"decision_id": ids[winner].String(), "outcome": verdict})
				require.NoError(t, svc.DrainAsync(ctx))
				check(verdict == "correct")
			}
			if *handoffDirectory != "" {
				out, err := os.OpenFile(filepath.Join(*handoffDirectory, fmt.Sprintf("checks-%d.json", winner)), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
				require.NoError(t, err)
				err = json.NewEncoder(out).Encode(replies)
				require.NoError(t, out.Close())
				require.NoError(t, err)
			}
		})
	}
}

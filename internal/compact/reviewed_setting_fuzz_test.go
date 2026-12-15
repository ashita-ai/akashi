package compact_test

import (
	"strconv"
	"testing"

	"github.com/google/uuid"

	"github.com/ashita-ai/akashi/internal/compact"
	"github.com/ashita-ai/akashi/internal/model"
)

// An exact setting has no ranking tie to break after a direct review. Moving
// the winner to the top must not bypass a blocker on the opposing declaration.
func FuzzReviewedSettingOrder(f *testing.F) {
	for _, flag := range []uint16{0, 1, 2, 4, 8, 16, 32, 64, 128, 256, 512, 1024} {
		f.Add(int64(17), int64(43), flag)
	}
	f.Fuzz(func(t *testing.T, x, y int64, flags uint16) {
		if x == y {
			t.Skip()
		}
		const name = "preview.minutes"
		declaration := func(id byte, n int64) model.Decision {
			b := model.Binding{Parameter: name, Value: strconv.FormatInt(n, 10)}
			if err := b.Canonicalize(); err != nil {
				t.Fatal(err)
			}
			return model.Decision{ID: uuid.UUID{id}, Outcome: "Set " + name + " to " + b.Value, Bindings: []model.Binding{b}}
		}
		winner, other := declaration(1, x), declaration(2, y)
		winner.ConflictFate.Won = 1
		other.ConflictFate = model.ConflictFate{Lost: 1, OverriddenBy: winner.ID}
		flag := func(bit uint) bool { return flags&(1<<bit) != 0 }
		other.PendingReplacement = flag(0)
		other.ConflictCitationBlocked = flag(1)
		if flag(2) {
			other.ConflictCount++
		}
		if flag(3) {
			other.ConflictFate.ResolvedNoWinner++
		}
		winner.PendingReplacement = flag(4)
		winner.ConflictCitationBlocked = flag(5)
		if flag(6) {
			winner.ConflictCount++
		}
		winner.AssessmentUnavailable = flag(7)
		if flag(8) {
			other.ConflictFate = model.ConflictFate{Lost: 2}
		}
		resp := model.CheckResponse{HasPrecedent: true, DeclaredBindingKey: name, BindingMatchesIncomplete: flag(9)}
		// Popularity should not block a direct win for an exact setting.
		if flag(10) {
			winner.PrecedentCitationCount = 7
		}
		const blockers = (1 << 10) - 1
		for _, pair := range [][]model.Decision{{winner, other}, {other, winner}} {
			resp.Decisions = pair
			got := compact.CheckResult(resp, true)
			hint := got["precedent_ref_hint"]
			if flags&blockers != 0 {
				if hint != nil || got["action_needed"] != true {
					t.Fatalf("blocked pair, first %v: hint %v action %v", pair[0].ID, hint, got["action_needed"])
				}
			} else if hint != winner.ID.String() || got["action_needed"] != false {
				t.Fatalf("clear pair: hint %v action %v", hint, got["action_needed"])
			}
		}
	})
}

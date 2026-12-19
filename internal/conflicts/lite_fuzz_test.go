package conflicts

import (
	"testing"

	"github.com/ashita-ai/akashi/internal/model"
)

// A decision can arrive before or after its counterpart. Both the normal
// scorer and the strict older-candidate check must agree in either order.
func FuzzLiteConflictOrder(f *testing.F) {
	f.Add("Set limit to between 2 and 5 minutes.", "limit < 120s")
	f.Add("Keep weight between -.2 and .1.", "weight must be in (.1, .5]")
	f.Add("Set the queue size to a value in [2, 4).", "queue size must be exactly 4.")
	f.Add("minimum allowed buffer is 3", "maximum allowed buffer is 2")
	f.Add("limit < 1h", "limit >= 60 minutes")
	f.Add("drift < -.5s", "drift >= -500ms")
	f.Add("Always publish results on commit.", "Do not publish results on every commit.")
	f.Add("Reviewed billing: no issues found.", "Reviewed billing: found 1 bug.")
	f.Add("DB_ENGINE=postgres", "DB_ENGINE=mysql")
	f.Add("Enable TLS.", "Disable TLS.")
	f.Add("Show the badge during preview.", "Keep the badge hidden during preview.")
	f.Add("Keep log streaming on while editing.", "Disable log streaming while editing.")
	f.Add("Show only active entries.", "Display active and resolved entries.")
	f.Add("Agents must enable build logs.", "Agents must disable build logs.")
	f.Add("Workers must not disable previews.", "Workers must never enable previews.")
	f.Add("Writers should prohibit guest exports.", "Writers should permit guest exports.")
	f.Add("Don't log access tokens.", "Never log access tokens.")
	f.Add("Set API timeout to 1.5 seconds.", "Set API timeout to 1500 milliseconds.")
	f.Add("Retain invoices for at least 30 days.", "Retain invoices for 25 days maximum.")
	f.Add("MAX_WORKERS=9223372036854775808", "MAX_WORKERS=1")
	f.Add("Disable retries. Report errors.", "Enable retries. Report errors.")
	f.Add("Use Redis in production.", "Use Memcached in staging.")
	f.Add("a\xff\n", "")
	f.Fuzz(func(t *testing.T, a, b string) {
		if len(a)+len(b) > 4096 {
			t.Skip()
		}
		left := parseLiteOutcome(a)
		right := parseLiteOutcome(b)
		fwd, rev := scoreLiteOutcomes(left, right), scoreLiteOutcomes(right, left)
		topic, div := fwd.topic, fwd.divergence
		if topic != rev.topic || div != rev.divergence || topic < 0 || topic > 1 || div < 0 || div > 1 || fwd.basis != rev.basis {
			t.Fatalf("inconsistent evidence (%v, %v, %s) vs (%v, %v, %s)", topic, div, fwd.basis, rev.topic, rev.divergence, rev.basis)
		}
		if same := scoreLiteOutcomes(left, left); meetsLiteThreshold(same.topic, same.divergence) {
			t.Fatal("identical decision flagged")
		}
		a, b = model.WithoutGitTrailers(a), model.WithoutGitTrailers(b)
		if liteSingleInstruction(a) && liteSingleInstruction(b) {
			opposed := explicitlyOppose(a, b)
			if opposed != explicitlyOppose(b, a) {
				t.Fatal("asymmetric older candidate check")
			}
			if opposed && !meetsLiteThreshold(topic, div) {
				t.Fatal("older candidate rejected in recent window")
			}
		}
	})
}

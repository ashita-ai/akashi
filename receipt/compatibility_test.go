package receipt_test

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/ashita-ai/akashi/receipt"
)

// The v1 fixture contains public demo keys only. Its signatures were
// cross-checked independently using Node's Ed25519 verifier.

//go:embed testdata/v1/policy.json
var publicPolicy []byte

//go:embed testdata/v1/plan.json
var approvedPlan []byte

//go:embed testdata/v1/trail.json
var completedTrail []byte

func readExample(t testing.TB) (receipt.Policy, receipt.Plan, receipt.Trail) {
	t.Helper()
	policy, err := receipt.Decode[receipt.Policy](bytes.NewReader(publicPolicy))
	require.NoError(t, err)
	plan, err := receipt.Decode[receipt.Plan](bytes.NewReader(approvedPlan))
	require.NoError(t, err)
	trail, err := receipt.Decode[receipt.Trail](bytes.NewReader(completedTrail))
	require.NoError(t, err)
	return policy, plan, trail
}

func TestV1Receipt(t *testing.T) {
	p, plan, v := readExample(t)
	g := v.Execution.Grant
	require.NoError(t, receipt.Check(p, plan, g, time.Unix(g.ApprovedAt, 0)))
	require.Error(t, receipt.Check(p, plan, g, time.Unix(g.ExpiresAt, 0)))
	require.NoError(t, receipt.RequireApplied(p, plan, v, time.Unix(g.ExpiresAt, 0)))
	require.Equal(t, receipt.Digest([]byte("A,C\n")), plan.StateSHA256)
	require.Equal(t, receipt.Digest([]byte("Shelf 3 archive contains A,C\n")), v.ObservationSHA256)
}

// Mutate a span of a valid document so the fuzzer can reach signature
// checks without first inventing a well-formed trail. Only insignificant
// JSON whitespace may change in this particular signed example.
func FuzzSignedTrail(f *testing.F) {
	p, plan, v := readExample(f)
	original, err := json.Marshal(v)
	require.NoError(f, err)
	at := time.Unix(v.ObservedAt, 0)
	for _, s := range []string{"archive", "applied", "shelf/3", "output_sha256", "signature", "observed_at"} {
		i := bytes.Index(original, []byte(s))
		if i >= 0 {
			f.Add(i, uint8(1), []byte("X"))
		}
	}
	f.Add(0, uint8(0), []byte(" "))
	f.Fuzz(func(t *testing.T, offset int, n uint8, replacement []byte) {
		if len(replacement) > 4096 {
			return
		}
		i := offset % (len(original) + 1)
		if i < 0 {
			i = -i
		}
		b := append([]byte(nil), original[:i]...)
		b = append(b, replacement...)
		b = append(b, original[min(i+int(n), len(original)):]...)
		candidate, err := receipt.Decode[receipt.Trail](bytes.NewReader(b))
		if err != nil {
			return
		}
		var compact bytes.Buffer
		require.NoError(t, json.Compact(&compact, b))
		matches := bytes.Equal(compact.Bytes(), original)
		verdict := receipt.RequireApplied(p, plan, candidate, at)
		if matches != (verdict == nil) {
			t.Fatalf("matches %t, result %v", matches, verdict)
		}
	})
}

// Hold the signed request fixed and vary the policy independently. Reducing
// the lifetime, changing the scope or revoking the request must fail closed.
func FuzzPolicyChanges(f *testing.F) {
	p, plan, trail := readExample(f)
	grant := trail.Execution.Grant
	at := time.Unix(grant.ApprovedAt, 0)
	lifetime := grant.ExpiresAt - grant.ApprovedAt
	for _, n := range []int64{-1, 0, lifetime - 1, lifetime, lifetime + 1} {
		f.Add(p.Scope.Resource, n, false, []byte(p.Executor))
	}
	f.Add(p.Scope.Resource, lifetime, true, []byte(p.Executor))
	f.Add("other", lifetime, false, []byte(p.Executor))
	f.Add(p.Scope.Resource, lifetime, false, []byte(p.Observer))
	f.Fuzz(func(t *testing.T, resource string, limit int64, revoke bool, executor []byte) {
		policy := p
		policy.Scope.Resource = resource
		policy.MaxSeconds = limit
		policy.Executor = executor
		if revoke {
			policy.Revoked = append(policy.Revoked, plan.RequestID)
		}
		want := !revoke && resource == plan.Scope.Resource && limit >= lifetime && bytes.Equal(executor, p.Executor)
		if err := receipt.Check(policy, plan, grant, at); (err == nil) != want {
			t.Fatalf("expected success %v, got %v", want, err)
		}
	})
}

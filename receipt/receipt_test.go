package receipt_test

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/ashita-ai/akashi/receipt"
)

var now = time.Unix(1800000000, 0)

type fixture struct {
	keys   [4]ed25519.PrivateKey
	policy receipt.Policy
	plan   receipt.Plan
	trail  receipt.Trail
}

func scenario(t testing.TB) fixture {
	t.Helper()
	f := fixture{}
	p := &f.policy
	p.Scope = receipt.Scope{Project: "library", AgentID: "catalog", Action: "archive", Resource: "shelf/3"}
	p.MaxSeconds = 600
	for i, dst := range []*ed25519.PublicKey{&p.Requester, &p.Approver, &p.Executor, &p.Observer} {
		pub, priv, err := ed25519.GenerateKey(rand.Reader)
		require.NoError(t, err)
		*dst, f.keys[i] = pub, priv
	}
	f.plan = receipt.Plan{
		Scope: p.Scope, RolesSHA256: p.RolesDigest(), RequestID: uuid.New(), DecisionID: uuid.New(),
		ContentHash:     "v2:" + strings.Repeat("a", 64),
		OperationSHA256: receipt.Digest([]byte("archive volumes A and C")),
		StateSHA256:     receipt.Digest([]byte("version 42")),
	}
	f.sign(t, now.Unix(), now.Unix()+60, now.Unix()+1, now.Unix()+2)
	return f
}

func (f *fixture) sign(t testing.TB, start, end, ran, seen int64) {
	t.Helper()
	intent, err := receipt.Request(f.plan, start, f.keys[0])
	require.NoError(t, err)
	grant, err := receipt.Approve(intent, start, end, f.keys[1])
	require.NoError(t, err)
	execution, err := receipt.Record(grant, ran, "applied", receipt.Digest([]byte("commit 52")), f.keys[2])
	require.NoError(t, err)
	f.trail, err = receipt.Observe(execution, seen, receipt.Digest([]byte("checked volumes A and C")), f.keys[3])
	require.NoError(t, err)
}

func TestChecksAreDifferent(t *testing.T) {
	f := scenario(t)
	grant := f.trail.Execution.Grant
	require.NoError(t, receipt.Check(f.policy, f.plan, grant, now))
	assert.Error(t, receipt.Check(f.policy, f.plan, grant, now.Add(-time.Nanosecond)))
	assert.Error(t, receipt.Check(f.policy, f.plan, grant, now.Add(time.Minute)))
	assert.Error(t, receipt.Audit(f.policy, f.plan, f.trail, now))
	assert.NoError(t, receipt.Audit(f.policy, f.plan, f.trail, now.Add(time.Hour)))
}

func TestChangedInputs(t *testing.T) {
	for name, edit := range map[string]func(*fixture){
		"decision":    func(f *fixture) { f.plan.DecisionID = uuid.New() },
		"request":     func(f *fixture) { f.plan.RequestID = uuid.New() },
		"subject":     func(f *fixture) { f.plan.ContentHash = "v2:" + strings.Repeat("b", 64) },
		"scope":       func(f *fixture) { f.policy.Scope.Project = "elsewhere" },
		"tenant":      func(f *fixture) { f.policy.Scope.OrgID = uuid.New() },
		"agent":       func(f *fixture) { f.policy.Scope.AgentID = "other" },
		"resource":    func(f *fixture) { f.plan.Scope.Resource = "shelf/2" },
		"action":      func(f *fixture) { f.plan.Scope.Action = "erase" },
		"state":       func(f *fixture) { f.plan.StateSHA256 = receipt.Digest([]byte("version 43")) },
		"payload":     func(f *fixture) { f.plan.OperationSHA256 = receipt.Digest([]byte("archive all")) },
		"revoked":     func(f *fixture) { f.policy.Revoked = []uuid.UUID{f.plan.RequestID} },
		"lifetime":    func(f *fixture) { f.policy.MaxSeconds = 59 },
		"key removed": func(f *fixture) { f.policy.Observer = nil },
		"same key":    func(f *fixture) { f.policy.Approver = f.policy.Requester },
		"synthetic":   func(f *fixture) { f.trail.Execution.Grant.Intent.Signature = nil },
		"extension":   func(f *fixture) { f.trail.Execution.Grant.ExpiresAt++ },
	} {
		t.Run(name, func(t *testing.T) {
			f := scenario(t)
			edit(&f)
			assert.Error(t, receipt.Check(f.policy, f.plan, f.trail.Execution.Grant, now))
			assert.Error(t, receipt.Audit(f.policy, f.plan, f.trail, now.Add(time.Hour)))
		})
	}
}

func TestAuditRejectsAlteredOrIncompleteRecords(t *testing.T) {
	for name, edit := range map[string]func(*receipt.Trail){
		"missing executor":   func(r *receipt.Trail) { r.Execution.Signature = nil },
		"missing observer":   func(r *receipt.Trail) { r.Signature = nil },
		"result":             func(r *receipt.Trail) { r.Execution.Result = "failed" },
		"execution evidence": func(r *receipt.Trail) { r.Execution.OutputSHA256 = receipt.Digest(nil) },
		"observation":        func(r *receipt.Trail) { r.ObservationSHA256 = receipt.Digest(nil) },
		"observation time":   func(r *receipt.Trail) { r.ObservedAt++ },
	} {
		t.Run(name, func(t *testing.T) {
			f := scenario(t)
			edit(&f.trail)
			assert.Error(t, receipt.Audit(f.policy, f.plan, f.trail, now.Add(time.Hour)))
		})
	}
}

func TestForgedSignaturesAndWrongRoles(t *testing.T) {
	f := scenario(t)
	expiry := now.Add(time.Hour)
	for name, field := range map[string]func(*receipt.Trail) *[]byte{
		"request":     func(r *receipt.Trail) *[]byte { return &r.Execution.Grant.Intent.Signature },
		"approval":    func(r *receipt.Trail) *[]byte { return &r.Execution.Grant.Signature },
		"execution":   func(r *receipt.Trail) *[]byte { return &r.Execution.Signature },
		"observation": func(r *receipt.Trail) *[]byte { return &r.Signature },
	} {
		t.Run(name, func(t *testing.T) {
			trail := f.trail
			dst := field(&trail)
			*dst = append([]byte(nil), (*dst)...)
			(*dst)[0] ^= 1
			require.ErrorContains(t, receipt.Audit(f.policy, f.plan, trail, expiry), name)
		})
	}
	intent := f.trail.Execution.Grant.Intent
	forged, err := receipt.Approve(intent, now.Unix(), now.Unix()+1, f.keys[0])
	require.NoError(t, err)
	require.ErrorContains(t, receipt.Check(f.policy, f.plan, forged, now), "approval")
	f.policy.Executor, f.policy.Observer = f.policy.Observer, f.policy.Executor
	require.ErrorContains(t, receipt.Check(f.policy, f.plan, f.trail.Execution.Grant, now), "role keys changed")
}

func TestRejectedStatements(t *testing.T) {
	f := scenario(t)
	at := now.Unix()
	for _, change := range []func(*receipt.Plan){
		func(p *receipt.Plan) { p.Scope.Resource = "*" },
		func(p *receipt.Plan) { p.Scope.Action = "\narchive" },
		func(p *receipt.Plan) { p.Scope.Project = "\xff" },
		func(p *receipt.Plan) { p.ContentHash = strings.Repeat("a", 64) },
		func(p *receipt.Plan) { p.StateSHA256 = "invalid" },
		func(p *receipt.Plan) { p.RequestID = uuid.Nil },
		func(p *receipt.Plan) { p.DecisionID = uuid.Nil },
	} {
		plan := f.plan
		change(&plan)
		_, err := receipt.Request(plan, at, f.keys[0])
		require.Error(t, err)
	}
	_, err := receipt.Request(f.plan, at, nil)
	require.Error(t, err)
	_, err = receipt.Request(f.plan, at, ed25519.PrivateKey{1})
	require.Error(t, err)
	g := f.trail.Execution.Grant
	_, err = receipt.Approve(g.Intent, at-1, at+2, f.keys[1])
	require.Error(t, err)
	_, err = receipt.Record(g, at, "unknown", receipt.Digest(nil), f.keys[2])
	require.Error(t, err)
	_, err = receipt.Observe(f.trail.Execution, at, receipt.Digest(nil), f.keys[3])
	require.Error(t, err)
	failed, err := receipt.Record(g, at, "failed", receipt.Digest([]byte("rolled back")), f.keys[2])
	require.NoError(t, err)
	trail, err := receipt.Observe(failed, at, receipt.Digest([]byte("unchanged")), f.keys[3])
	require.NoError(t, err)
	require.NoError(t, receipt.Audit(f.policy, f.plan, trail, now))
}

// Use valid signatures even for out-of-window attempts. A negative result
// must follow the time policy, rather than a broken signature.
func FuzzExecutionWindow(f *testing.F) {
	s := scenario(f)
	f.Add(int64(60), int64(0), int64(0))
	f.Add(int64(60), int64(59), int64(70))
	f.Add(int64(60), int64(60), int64(70))
	f.Add(int64(600), int64(-1), int64(1))
	f.Add(int64(601), int64(2), int64(5))
	f.Fuzz(func(t *testing.T, duration, elapsed, seen int64) {
		if duration <= 0 || duration > 1<<60 || elapsed <= -now.Unix() || elapsed > 1<<60 || seen < elapsed || seen > 1<<60 {
			return
		}
		fx := s
		at := now.Unix()
		fx.sign(t, at, at+duration, at+elapsed, at+seen)
		auditAt := now.Add(time.Hour)
		ok := duration <= fx.policy.MaxSeconds && elapsed >= 0 && elapsed < duration && seen <= 3600
		err := receipt.Audit(fx.policy, fx.plan, fx.trail, auditAt)
		if (err == nil) != ok {
			t.Fatalf("unexpected verdict %v, expected success %t", err, ok)
		}
	})
}

func TestRequireApplied(t *testing.T) {
	f := scenario(t)
	later := now.Add(time.Hour)
	require.ErrorContains(t, receipt.RequireApplied(f.policy, f.plan, f.trail, later), "no expected observation")
	f.plan.ExpectedObservationSHA256 = f.trail.ObservationSHA256
	require.Error(t, receipt.RequireApplied(f.policy, f.plan, f.trail, later), "cannot add a condition after approval")
	f.sign(t, now.Unix(), now.Unix()+60, now.Unix()+1, now.Unix()+2)
	require.NoError(t, receipt.RequireApplied(f.policy, f.plan, f.trail, later))
	exec := f.trail.Execution
	other, err := receipt.Observe(exec, exec.ExecutedAt, receipt.Digest([]byte("unexpected")), f.keys[3])
	require.NoError(t, err)
	require.NoError(t, receipt.Audit(f.policy, f.plan, other, later))
	require.ErrorContains(t, receipt.RequireApplied(f.policy, f.plan, other, later), "differs")
	failed, err := receipt.Record(exec.Grant, exec.ExecutedAt, "failed", exec.OutputSHA256, f.keys[2])
	require.NoError(t, err)
	trail, err := receipt.Observe(failed, failed.ExecutedAt, f.plan.ExpectedObservationSHA256, f.keys[3])
	require.NoError(t, err)
	require.ErrorContains(t, receipt.RequireApplied(f.policy, f.plan, trail, later), "reported failure")
}

func TestPolicyConfiguration(t *testing.T) {
	f := scenario(t)
	for _, key := range []ed25519.PublicKey{nil, {}, make([]byte, ed25519.PublicKeySize), f.policy.Requester} {
		p := f.policy
		p.Observer = key
		plan := f.plan
		plan.RolesSHA256 = p.RolesDigest()
		require.Error(t, p.ValidatePlan(plan))
	}
	p := f.policy
	p.Revoked = []uuid.UUID{uuid.New(), uuid.New()}
	require.NoError(t, p.ValidatePlan(f.plan))
	p.MaxSeconds = 0
	require.Error(t, p.ValidatePlan(f.plan))
}

// Deliberately separate these clocks. If request and approval coincide,
// rejecting future requests can mask a missing grant-start check.
func TestReceiptTimeBoundaries(t *testing.T) {
	f := scenario(t)
	g := f.trail.Execution.Grant
	require.ErrorContains(t, receipt.VerifyRequest(f.policy, f.plan, g.Intent, now.Add(-time.Second)), "request time")
	future, err := receipt.Approve(g.Intent, now.Unix()+10, now.Unix()+30, f.keys[1])
	require.NoError(t, err)
	require.ErrorContains(t, receipt.Check(f.policy, f.plan, future, now), "outside approval interval")
	require.NoError(t, receipt.Check(f.policy, f.plan, future, now.Add(10*time.Second)))
	require.ErrorContains(t, receipt.VerifyExecution(f.policy, f.plan, f.trail.Execution, now), "future")
	require.ErrorContains(t, receipt.Audit(f.policy, f.plan, f.trail, now.Add(time.Second)), "observation time")

	// A signer outside the SDK can produce an authentic but impossible
	// observation. The verifier needs its own check of event ordering.
	v := f.trail
	v.ObservedAt = v.Execution.ExecutedAt - 1
	v.Signature = nil
	payload, err := json.Marshal(v)
	require.NoError(t, err)
	v.Signature = ed25519.Sign(f.keys[3], append([]byte("akashi/action/v1/observation\n"), payload...))
	require.ErrorContains(t, receipt.Audit(f.policy, f.plan, v, now.Add(time.Hour)), "observation time")
}

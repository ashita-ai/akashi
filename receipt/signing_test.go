package receipt_test

import (
	"crypto/ed25519"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/ashita-ai/akashi/receipt"
)

func TestExternalSignerMatchesPublishedFixture(t *testing.T) {
	p, plan, trail := readExample(t)
	e := trail.Execution
	g := e.Grant
	i := g.Intent
	at := time.Unix(g.ApprovedAt, 0)
	later := time.Unix(g.ExpiresAt+1, 0)
	_, err := receipt.SigningBytes(p, plan, i, at)
	require.Error(t, err)
	sig := i.Signature
	i.Signature = nil
	msg, err := receipt.SigningBytes(p, plan, i, at)
	require.NoError(t, err)
	require.True(t, ed25519.Verify(p.Requester, msg, sig))
	sig, g.Signature = g.Signature, nil
	msg, err = receipt.SigningBytes(p, plan, g, at)
	require.NoError(t, err)
	require.True(t, ed25519.Verify(p.Approver, msg, sig))
	_, err = receipt.SigningBytes(p, plan, g, later)
	require.Error(t, err)
	sig, e.Signature = e.Signature, nil
	msg, err = receipt.SigningBytes(p, plan, e, later)
	require.NoError(t, err)
	require.True(t, ed25519.Verify(p.Executor, msg, sig))
	sig, trail.Signature = trail.Signature, nil
	msg, err = receipt.SigningBytes(p, plan, trail, later)
	require.NoError(t, err)
	require.True(t, ed25519.Verify(p.Observer, msg, sig))
}

func TestExternalSignerRejectsBadDraft(t *testing.T) {
	f := scenario(t)
	v := f.trail
	v.Signature = nil
	at := now.Add(time.Minute)
	bad := f.plan
	bad.Scope.Project = "other"
	_, err := receipt.SigningBytes(f.policy, bad, v, at)
	require.Error(t, err)
	for _, edit := range []func(*receipt.Trail){
		func(v *receipt.Trail) { v.Execution.Grant.Intent.RequestedAt-- },
		func(v *receipt.Trail) { v.Execution.Grant.ExpiresAt++ },
		func(v *receipt.Trail) { v.Execution.OutputSHA256 = receipt.Digest(nil) },
		func(v *receipt.Trail) { v.ObservedAt = v.Execution.ExecutedAt - 1 },
		func(v *receipt.Trail) { v.ObservedAt = at.Unix() + 1 },
		func(v *receipt.Trail) { v.ObservationSHA256 = "" },
	} {
		draft := v
		edit(&draft)
		msg, err := receipt.SigningBytes(f.policy, f.plan, draft, at)
		require.Error(t, err)
		require.Empty(t, msg)
	}
}

func FuzzDetachedStatements(f *testing.F) {
	p, plan, v := readExample(f)
	e := v.Execution
	g := e.Grant
	i := g.Intent
	f.Add(byte(0), i.RequestedAt)
	f.Add(byte(1), g.ApprovedAt)
	f.Add(byte(2), e.ExecutedAt)
	f.Add(byte(3), v.ObservedAt)
	f.Add(byte(0), int64(0))
	f.Add(byte(0), i.RequestedAt+1)
	f.Add(byte(1), i.RequestedAt-1)
	f.Add(byte(2), g.ExpiresAt)
	f.Add(byte(2), g.ApprovedAt-1)
	f.Add(byte(3), int64(-1))
	f.Fuzz(func(t *testing.T, role byte, when int64) {
		at := time.Unix(g.ApprovedAt, 0)
		later := time.Unix(v.ObservedAt+1, 0)
		var key ed25519.PublicKey
		var sig, msg []byte
		var err error
		var original int64
		var admissible bool
		switch role % 4 {
		case 0:
			admissible = when > 0 && when <= at.Unix()
			d := i
			key, sig, original = p.Requester, d.Signature, d.RequestedAt
			d.Signature, d.RequestedAt = nil, when
			msg, err = receipt.SigningBytes(p, plan, d, at)
		case 1:
			admissible = when >= i.RequestedAt && when <= at.Unix() && when < g.ExpiresAt && g.ExpiresAt-when <= p.MaxSeconds
			d := g
			key, sig, original = p.Approver, d.Signature, d.ApprovedAt
			d.Signature, d.ApprovedAt = nil, when
			msg, err = receipt.SigningBytes(p, plan, d, at)
		case 2:
			admissible = when >= g.ApprovedAt && when < g.ExpiresAt && when <= later.Unix()
			d := e
			key, sig, original = p.Executor, d.Signature, d.ExecutedAt
			d.Signature, d.ExecutedAt = nil, when
			msg, err = receipt.SigningBytes(p, plan, d, later)
		case 3:
			admissible = when >= e.ExecutedAt && when <= later.Unix()
			d := v
			key, sig, original = p.Observer, d.Signature, d.ObservedAt
			d.Signature, d.ObservedAt = nil, when
			msg, err = receipt.SigningBytes(p, plan, d, later)
		}
		// Enforce two separate invariants. A signer must never receive a
		// message for an impossible event, even if it would later fail audit.
		require.Equal(t, admissible, err == nil)
		if !admissible {
			require.Empty(t, msg)
			return
		}
		require.Equal(t, when == original, ed25519.Verify(key, msg, sig))
	})
}

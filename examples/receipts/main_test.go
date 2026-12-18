package main

import (
	"database/sql"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/ashita-ai/akashi/receipt"
)

func TestDemo(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "demo")
	require.NoError(t, demo(t.Context(), dir))
	require.Error(t, demo(t.Context(), dir), "must never reuse a directory")
}

func TestOneRequestOneChange(t *testing.T) {
	p, keys, err := demoKeys()
	require.NoError(t, err)
	plan := receipt.Plan{Scope: p.Scope, RequestID: uuid.New(), DecisionID: uuid.New(), ContentHash: "v2:" + receipt.Digest([]byte("example")),
		RolesSHA256: p.RolesDigest(), OperationSHA256: receipt.Digest([]byte(operation)), StateSHA256: receipt.Digest([]byte("A,C\n"))}
	now := time.Now().Unix()
	intent, err := receipt.Request(plan, now, keys[0])
	require.NoError(t, err)
	grant, err := receipt.Approve(intent, now, now+300, keys[1])
	require.NoError(t, err)
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "target ?#.db")
	db, err := openShelf(path)
	require.NoError(t, err)
	defer func() { _ = db.Close() }()
	require.NoError(t, initShelf(ctx, db))
	require.ErrorContains(t, apply(ctx, db, p, plan, grant, keys[2]), "differs")
	_, err = db.ExecContext(ctx, "UPDATE shelf SET eligible=? WHERE id=3", "A,C\n")
	require.NoError(t, err)
	// Fail after the UPDATE. Neither side of the transaction can survive.
	require.ErrorContains(t, apply(ctx, db, p, plan, grant, keys[0]), "execution signature")
	var archived, eligible string
	var consumed int
	require.NoError(t, db.QueryRowContext(ctx, "SELECT archived,eligible,(SELECT count(*) FROM applied) FROM shelf").Scan(&archived, &eligible, &consumed))
	require.Empty(t, archived)
	require.Equal(t, "A,C\n", eligible)
	require.Zero(t, consumed)
	const attempts = 32
	start := make(chan struct{})
	results := make(chan error, attempts)
	for range attempts {
		go func() {
			<-start
			err := apply(ctx, db, p, plan, grant, keys[2])
			results <- err
		}()
	}
	close(start)
	accepted := 0
	for range attempts {
		err := <-results
		if errors.Is(err, errConsumed) {
			continue
		}
		require.NoError(t, err)
		accepted++
	}
	require.Equal(t, 1, accepted)
	require.NoError(t, db.Close())
	reopened, err := openShelf(path)
	require.NoError(t, err)
	defer func() { _ = reopened.Close() }()
	require.ErrorIs(t, apply(ctx, reopened, p, plan, grant, keys[2]), errConsumed)
	require.NoError(t, reopened.QueryRowContext(ctx, "SELECT archived,eligible,(SELECT count(*) FROM applied) FROM shelf").Scan(&archived, &eligible, &consumed))
	require.Equal(t, "A,C\n", archived)
	require.Empty(t, eligible)
	require.Equal(t, 1, consumed)
}

// Compare an actual SQLite transaction with a small independent model.
// Every attempt starts from the same grant. Even a failed signing step
// after UPDATE must leave both the row and request ID available for retry.
func FuzzArchiveTransaction(f *testing.F) {
	p, keys, err := demoKeys()
	require.NoError(f, err)
	f.Add([]byte("A,C\n"), []byte{1, 2, 3, 0, 0})
	f.Add([]byte("B,C\n"), []byte{0, 1, 2, 3})
	f.Add([]byte{0, 255}, []byte{3, 2, 1})
	f.Fuzz(func(t *testing.T, live, attempts []byte) {
		if len(live) > 1024 || len(attempts) == 0 || len(attempts) > 12 {
			return
		}
		ctx := t.Context()
		db, err := sql.Open("sqlite", ":memory:")
		require.NoError(t, err)
		db.SetMaxOpenConns(1)
		defer func() { _ = db.Close() }()
		require.NoError(t, initShelf(ctx, db))
		_, err = db.ExecContext(ctx, "UPDATE shelf SET eligible=? WHERE id=3", string(live))
		require.NoError(t, err)
		expected := receipt.Plan{Scope: p.Scope, RequestID: uuid.New(), DecisionID: uuid.New(), ContentHash: "v2:" + receipt.Digest([]byte("example")),
			RolesSHA256: p.RolesDigest(), OperationSHA256: receipt.Digest([]byte(operation)), StateSHA256: receipt.Digest([]byte("A,C\n"))}
		at := time.Now().Unix()
		intent, err := receipt.Request(expected, at, keys[0])
		require.NoError(t, err)
		grant, err := receipt.Approve(intent, at, at+300, keys[1])
		require.NoError(t, err)
		consumed := 0
		wantEligible, wantArchived := string(live), ""
		for _, b := range attempts {
			policy, plan, key := p, expected, keys[2]
			switch b % 5 {
			case 1:
				key = keys[3]
			case 2:
				policy.Revoked = []uuid.UUID{plan.RequestID}
			case 3:
				plan.DecisionID = uuid.New()
			case 4:
				policy.MaxSeconds = 30
			}
			success := consumed == 0 && string(live) == "A,C\n" && b%5 == 0
			err := apply(ctx, db, policy, plan, grant, key)
			if success {
				require.NoError(t, err)
				consumed = 1
				wantArchived, wantEligible = string(live), ""
			} else {
				require.Error(t, err)
			}
			var eligible, archived string
			var count int
			require.NoError(t, db.QueryRowContext(ctx, "SELECT eligible,archived,(SELECT count(*) FROM applied) FROM shelf").Scan(&eligible, &archived, &count))
			require.Equal(t, wantEligible, eligible)
			require.Equal(t, wantArchived, archived)
			require.Equal(t, consumed, count)
		}
	})
}

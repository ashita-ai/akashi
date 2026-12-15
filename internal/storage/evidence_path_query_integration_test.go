//go:build !lite && integration

package storage_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/ashita-ai/akashi/internal/model"
	"github.com/ashita-ai/akashi/internal/storage"
)

func TestPostgresQueryEvidencePath(t *testing.T) {
	checkReferenceQueries(t, testDB, isolatedTestOrg(t), isolatedTestOrg(t))
}

func TestPostgresQueryEvidencePathRejectsTombstoneAndForeignEvidence(t *testing.T) {
	ctx := t.Context()
	org, other := isolatedTestOrg(t), isolatedTestOrg(t)
	path := "docs/cache.md"
	p := storage.CreateTraceParams{OrgID: org, AgentID: "planner",
		Decision: model.Decision{DecisionType: "architecture", Outcome: "Keep the agreed duration", Confidence: 0.9},
		Evidence: []model.Evidence{{SourceType: model.SourceDocument, SourceURI: &path, Content: "Policy"}},
	}
	_, first, err := testDB.CreateTraceTx(ctx, p)
	require.NoError(t, err)
	_, second, err := testDB.CreateTraceTx(ctx, p)
	require.NoError(t, err)

	// Simulate a tombstone with the original outcome and evidence still present.
	_, err = testDB.Pool().Exec(ctx, `INSERT INTO decision_erasures(decision_id,org_id,erased_by,original_hash,erased_hash)
 VALUES($1,$2,'operator','old','erased')`, first.ID, org)
	require.NoError(t, err)
	// The evidence organization and owner have independent foreign keys.
	_, err = testDB.Pool().Exec(ctx, `UPDATE evidence SET org_id=$1 WHERE org_id=$2 AND decision_id=$3`, other, org, second.ID)
	require.NoError(t, err)
	req := model.QueryRequest{EvidencePath: path}
	got, total, err := testDB.QueryDecisions(ctx, org, req)
	require.NoError(t, err)
	require.Zero(t, total)
	require.Empty(t, got)
	got, total, err = testDB.QueryDecisions(ctx, other, req)
	require.NoError(t, err)
	require.Zero(t, total)
	require.Empty(t, got)
}

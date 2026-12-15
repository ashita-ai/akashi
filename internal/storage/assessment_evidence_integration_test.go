//go:build !lite && integration

package storage_test

import "testing"

func TestPostgresAssessmentEvidence(t *testing.T) {
	checkAssessmentEvidence(t, testDB, isolatedTestOrg(t))
}

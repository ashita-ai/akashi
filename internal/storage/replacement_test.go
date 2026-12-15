package storage_test

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"

	"github.com/ashita-ai/akashi/internal/model"
	"github.com/ashita-ai/akashi/internal/storage"
)

func TestNormalizeRevisionNote(t *testing.T) {
	a, b := uuid.New(), uuid.New()
	old := "Auto-resolved: decision " + a.String() + " superseded by revision " + uuid.NewString()
	for _, tc := range []struct {
		name, author, note, want string
	}{
		{"legacy automatic closure", "system:revision", old, storage.RevisionNote(a)},
		{"reviewer", "reviewer", old, old},
		{"amendment", "system:revision", old + " after approval", old + " after approval"},
		{"new automatic closure", "system:revision", storage.RevisionNote(b), storage.RevisionNote(b)},
		{"free text", "system:revision", "Only the first rule changed", "Only the first rule changed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pair := model.DecisionConflict{DecisionAID: a, DecisionBID: b, ResolvedBy: &tc.author, ResolutionNote: &tc.note}
			storage.NormalizeRevisionNote(&pair)
			assert.Equal(t, &tc.want, pair.ResolutionNote)
		})
	}
}

//go:build !lite

package conflicts

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/ashita-ai/akashi/internal/model"
)

func TestSameTicketDirectionRequiresDistinctInstants(t *testing.T) {
	now := time.Date(2026, time.July, 7, 12, 0, 0, 0, time.UTC)
	a := model.Decision{ID: uuid.New(), ValidFrom: now}
	b := model.Decision{ID: uuid.New(), ValidFrom: now.In(time.FixedZone("PDT", -7*3600))}
	for _, pair := range [][2]model.Decision{{a, b}, {b, a}} {
		_, _, ok := sameTicketDirection(pair[0], pair[1])
		require.False(t, ok, "same instant cannot justify either direction")

		// The validator can still select the retiring side from the text.
		newer, older, ok := validatorSideDecision("B", pair[0], pair[1])
		require.True(t, ok)
		require.Equal(t, pair[1].ID, newer.ID)
		require.Equal(t, pair[0].ID, older.ID)
	}

	b.ValidFrom = now.Add(time.Second)
	for _, pair := range [][2]model.Decision{{a, b}, {b, a}} {
		newer, older, ok := sameTicketDirection(pair[0], pair[1])
		require.True(t, ok)
		require.Equal(t, b.ID, newer.ID)
		require.Equal(t, a.ID, older.ID)
	}
}

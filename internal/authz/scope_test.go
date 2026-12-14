package authz_test

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/ashita-ai/akashi/internal/authz"
	"github.com/ashita-ai/akashi/internal/model"
)

func TestScopeAgents(t *testing.T) {
	grants := map[string]bool{"alpha": true, "beta": true, "hidden": false, "": true}
	for _, tt := range []struct {
		name      string
		grants    map[string]bool
		requested []string
		want      []string
		ok        bool
	}{
		{"admin", nil, nil, nil, true},
		{"admin with filter", nil, []string{"beta"}, []string{"beta"}, true},
		{"empty grants", map[string]bool{}, nil, nil, false},
		{"all allowed", grants, nil, []string{"alpha", "beta"}, true},
		{"intersection", grants, []string{"hidden", "beta", "other"}, []string{"beta"}, true},
		{"denied only", grants, []string{"hidden", "other", ""}, nil, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := model.QueryFilters{AgentIDs: tt.requested}
			assert.Equal(t, tt.ok, authz.ScopeAgents(&f, tt.grants))
			assert.Equal(t, tt.want, f.AgentIDs)
		})
	}
}

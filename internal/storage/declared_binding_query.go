package storage

import "github.com/ashita-ai/akashi/internal/model"

// DeclaredBindings aliases the binding ID and tenant so the existing
// decision filters remain unambiguous. Both stores enforce uniqueness on
// (decision_id, parameter_key), so filtering by b.parameter_key gives one
// row per owner before COUNT and LIMIT.
const DeclaredBindings = `(
	SELECT id AS binding_id, decision_id, org_id AS binding_org, parameter_key, parameter, value_key, value, provenance
	FROM decision_bindings WHERE provenance = 'declared'
) b`

// BindingOwner joins on both the tenant and the decision.
const BindingOwner = ` ON b.binding_org = decisions.org_id AND b.decision_id = decisions.id`

// DeclaredBindingColumns and AppendDeclaredBindingDest share the same column
// order for both stores. Only the requested declaration accompanies a decision.
const DeclaredBindingColumns = `, b.binding_id, b.decision_id, b.binding_org,
	b.parameter, b.parameter_key, b.value, b.value_key, b.provenance`

func AppendDeclaredBindingDest(dest []any, d *model.Decision) []any {
	d.Bindings = make([]model.Binding, 1)
	b := &d.Bindings[0]
	return append(dest, &b.ID, &b.DecisionID, &b.OrgID,
		&b.Parameter, &b.ParameterKey, &b.Value, &b.ValueKey, &b.Provenance)
}

package receipt

import (
	"errors"
	"time"

	"github.com/google/uuid"
)

// Coverage counts every inventory row exactly once. UnmatchedTrails counts
// extra submitted documents separately, including unauthenticated claims.
// No rate from this report describes work absent from the inventory.
type Coverage struct {
	Operations      int            `json:"operations"`
	Trails          int            `json:"trails"`
	UnmatchedTrails int            `json:"unmatched_trails"`
	Counts          map[string]int `json:"counts"`
	Exceptions      []Exception    `json:"exceptions"`
}

// Exception refers only to an ID supplied by the trusted inventory.
type Exception struct {
	RequestID uuid.UUID `json:"request_id"`
	Reason    string    `json:"reason"`
}

// Reconcile compares signed statements with an independently supplied
// inventory of executed plans for one scope and policy. A match requires
// a unique request and report, valid signatures, an applied result and
// matching signed expectation and observation digests. Reconcile does
// not have the evidence files, a live database or an execution gate.
func Reconcile(p Policy, inventory []Plan, trails []Trail, now time.Time) (Coverage, error) {
	if len(inventory) == 0 {
		return Coverage{}, errors.New("empty operation inventory")
	}
	if err := p.validateKeysAndLifetime(); err != nil {
		return Coverage{}, err
	}
	uses := make(map[uuid.UUID]int)
	for _, plan := range inventory {
		if err := plan.validate(); err != nil {
			return Coverage{}, err
		}
		if plan.Scope != p.Scope {
			return Coverage{}, errors.New("inventory outside policy scope")
		}
		uses[plan.RequestID]++
	}
	report := Coverage{Operations: len(inventory), Trails: len(trails), Counts: make(map[string]int), Exceptions: []Exception{}}
	byID := make(map[uuid.UUID][]int)
	for i, v := range trails {
		id := v.Execution.Grant.Intent.Plan.RequestID
		if uses[id] == 0 {
			report.UnmatchedTrails++
			continue
		}
		byID[id] = append(byID[id], i)
	}
	for _, plan := range inventory {
		id := plan.RequestID
		indices := byID[id]
		var reason string
		switch {
		case uses[id] > 1:
			reason = "duplicate_request"
		case len(indices) == 0:
			reason = "missing"
		case len(indices) > 1:
			reason = "duplicate_trail"
		default:
			v := trails[indices[0]]
			switch {
			case Audit(p, plan, v, now) != nil:
				reason = "unverified"
			case v.Execution.Result != "applied":
				reason = "reported_failure"
			case plan.ExpectedObservationSHA256 == "":
				reason = "no_expectation"
			case plan.ExpectedObservationSHA256 != v.ObservationSHA256:
				reason = "different_observation"
			default:
				reason = "matched"
			}
		}
		report.Counts[reason]++
		if reason != "matched" {
			report.Exceptions = append(report.Exceptions, Exception{RequestID: id, Reason: reason})
		}
	}
	return report, nil
}

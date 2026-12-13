package conflicts

import "context"

// CascadingValidator implements ADR-017 Decision 3: a two-stage LLM validation
// cascade. Stage 1 runs a cheap, fast screening model (e.g., gpt-5-mini) and
// immediately returns non-conflict verdicts ("complementary", "unrelated")
// without invoking Stage 2. When Stage 1 flags a potential conflict or
// evolution ("contradiction", "supersession", "refinement"), Stage 2 runs a
// stronger confirmation model (e.g., gpt-5) and returns its verdict.
//
// Per ADR-017 Decision 3, retaining {contradiction, supersession, refinement}
// from the mini screening pass preserves 89.2% of gold contradictions while
// eliminating the vast majority of expensive Stage 2 calls.
//
// Error semantics: if Stage 1 returns a transient error, CascadingValidator
// returns that error immediately rather than escalating to Stage 2, preserving
// the fail-safe validator contract (the scorer skips the candidate pair safely
// and retries on the next backfill pass rather than burning Stage 2 budget on
// broken inputs or network outages).
type CascadingValidator struct {
	screen  Validator
	confirm Validator
}

// NewCascadingValidator creates a two-stage cascading validator backed by a
// cheap screening Validator and a stronger confirmation Validator.
func NewCascadingValidator(screen, confirm Validator) *CascadingValidator {
	return &CascadingValidator{
		screen:  screen,
		confirm: confirm,
	}
}

// Validate runs Stage 1 screening and escalates to Stage 2 confirmation only
// when Stage 1 classifies the pair as contradiction, supersession, or refinement.
func (v *CascadingValidator) Validate(ctx context.Context, input ValidateInput) (ValidationResult, error) {
	if v.screen == nil && v.confirm == nil {
		return NoopValidator{}.Validate(ctx, input)
	}
	if v.screen == nil {
		return v.confirm.Validate(ctx, input)
	}
	if v.confirm == nil {
		return v.screen.Validate(ctx, input)
	}

	screenResult, err := v.screen.Validate(ctx, input)
	if err != nil {
		return ValidationResult{}, err
	}

	switch screenResult.Relationship {
	case "contradiction", "supersession", "refinement":
		return v.confirm.Validate(ctx, input)
	default:
		return screenResult, nil
	}
}

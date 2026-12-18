package receipt

import (
	"errors"
	"time"
)

// SigningBytes returns the exact v1 message for an external Ed25519 signer.
// Provide a trusted policy, an independently constructed plan, and the
// statement with its outer signature unset. Preceding signatures are required
// and verified. The caller must inspect the operation and evidence, decide
// whether to sign, and verify the completed statement before use.
//
// A grant must be live at now. An execution statement describes a past
// attempt, so its grant must have been live at the reported execution time.
// Call Check against fresh state before performing an operation.
func SigningBytes[T Intent | Grant | Execution | Trail](p Policy, expected Plan, draft T, now time.Time) ([]byte, error) {
	var role string
	var sig []byte
	var err error
	switch v := any(draft).(type) {
	case Intent:
		role, sig, err = "request", v.Signature, v.checkUnsigned(p, expected, now)
	case Grant:
		role, sig, err = "approval", v.Signature, v.checkUnsigned(p, expected, now)
	case Execution:
		role, sig, err = "execution", v.Signature, v.checkUnsigned(p, expected, now)
	case Trail:
		role, sig, err = "observation", v.Signature, v.checkUnsigned(p, expected, now)
	}
	if err != nil {
		return nil, err
	}
	if len(sig) != 0 {
		return nil, errors.New("statement already has a signature")
	}
	return message(role, draft)
}

package receipt

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
)

// Decode reads one v1 document, accepting indentation and trailing
// whitespace. Require the fixed wire layout so duplicate keys, alternate
// spellings, unknown fields and lossy Unicode decoding cannot change what
// a human reviewer sees without changing the verified document.
// Signature and policy checks are separate.
func Decode[T Policy | Plan | Intent | Grant | Execution | Trail](r io.Reader) (T, error) {
	const limit = 1 << 20
	var zero, v T
	raw, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return zero, err
	}
	if len(raw) > limit {
		return zero, errors.New("document exceeds 1 MiB")
	}
	var compact bytes.Buffer
	if json.Compact(&compact, raw) != nil || json.Unmarshal(raw, &v) != nil {
		return zero, errors.New("malformed receipt document")
	}
	canonical, err := json.Marshal(v)
	if err != nil || !bytes.Equal(compact.Bytes(), canonical) {
		return zero, errors.New("expected the exact v1 JSON fields, order and encoding")
	}
	return v, nil
}

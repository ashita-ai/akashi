package receipt_test

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/ashita-ai/akashi/receipt"
)

func TestWireFormat(t *testing.T) {
	f := scenario(t)
	b, err := json.MarshalIndent(f.trail, "", "  ")
	require.NoError(t, err)
	v, err := receipt.Decode[receipt.Trail](bytes.NewReader(b))
	require.NoError(t, err)
	require.Equal(t, f.trail, v)
	for _, bad := range []string{
		"null", string(b) + "{}", strings.Repeat(" ", 1<<20) + string(b),
		strings.Replace(string(b), `"result":`, `"result":"failed","result":`, 1),
		strings.Replace(string(b), `"result":`, `"Result":`, 1),
		strings.Replace(string(b), `"result":`, `"allowed":true,"result":`, 1),
		strings.Replace(string(b), "archive", "\xff", 1),
	} {
		_, err = receipt.Decode[receipt.Trail](strings.NewReader(bad))
		require.Error(t, err)
	}
}

func FuzzReceiptDecode(f *testing.F) {
	s := scenario(f)
	for _, v := range []any{s.trail, s.trail.Execution.Grant, s.policy, s.plan} {
		b, err := json.Marshal(v)
		require.NoError(f, err)
		f.Add(b)
	}
	f.Add([]byte(`{"signature":null,"Signature":"AA=="}`))
	f.Fuzz(func(t *testing.T, b []byte) {
		roundTrip[receipt.Policy](t, b)
		roundTrip[receipt.Trail](t, b)
		roundTrip[receipt.Grant](t, b)
	})
}

func roundTrip[T receipt.Policy | receipt.Trail | receipt.Grant](t *testing.T, b []byte) {
	v, err := receipt.Decode[T](bytes.NewReader(b))
	if err != nil {
		return
	}
	canonical, err := json.Marshal(v)
	require.NoError(t, err)
	again, err := receipt.Decode[T](bytes.NewReader(canonical))
	require.NoError(t, err)
	require.Equal(t, v, again)
}

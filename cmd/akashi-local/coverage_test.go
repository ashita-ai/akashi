package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"io"
	"testing"
	"testing/iotest"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/ashita-ai/akashi/receipt"
)

func TestInventoryLimits(t *testing.T) {
	plan, err := json.Marshal(receipt.Plan{RequestID: uuid.UUID{1}})
	require.NoError(t, err)
	row := append(bytes.Clone(plan), '\n')
	input := bytes.Repeat(row, 3)
	plans, err := scanInventory[receipt.Plan](bytes.NewReader(input), io.Discard, inventoryByteLimit, 3)
	require.NoError(t, err)
	require.Len(t, plans, 3)
	_, err = scanInventory[receipt.Plan](io.MultiReader(bytes.NewReader(input), bytes.NewReader(row)), io.Discard, inventoryByteLimit, 3)
	require.ErrorContains(t, err, "more than 3 rows")
	_, err = scanInventory[receipt.Plan](io.MultiReader(bytes.NewReader(row), iotest.ErrReader(io.ErrUnexpectedEOF)), io.Discard, inventoryByteLimit, 3)
	require.Error(t, err)

	// CRLF makes a valid stream one byte over the limit. A malformed
	// extra row would also fail without the aggregate size check.
	size := int64(len(input))
	_, err = scanInventory[receipt.Plan](bytes.NewReader(input), io.Discard, size, inventoryRowLimit)
	require.NoError(t, err)
	longer := append(bytes.Clone(input[:len(input)-1]), '\r', '\n')
	_, err = scanInventory[receipt.Plan](bytes.NewReader(longer), io.Discard, size, inventoryRowLimit)
	require.ErrorContains(t, err, "oversized")
}

// Exercise line endings, input fragmentation, blank records and incomplete
// writes. A successful parse must preserve every row and hash every byte.
func FuzzInventoryStreamLimits(f *testing.F) {
	plan := receipt.Plan{RequestID: uuid.UUID{1}}
	row, err := json.Marshal(plan)
	require.NoError(f, err)
	f.Add([]byte("\n"), []byte("\r\n"), false, int8(0), byte(1))
	f.Add([]byte("\n"), []byte("\r\n"), false, int8(-1), byte(1))
	f.Add([]byte("\n"), []byte("\r\n"), false, int8(1), byte(0))
	f.Add([]byte("\r\n"), []byte{}, true, int8(0), byte(5))
	f.Add([]byte("\n\n"), []byte(" "), false, int8(1), byte(3))
	f.Add([]byte("\n"), []byte("{"), true, int8(5), byte(4))
	f.Fuzz(func(t *testing.T, separator, tail []byte, fragment bool, extra int8, rows byte) {
		if len(separator)+len(tail) > 4096 {
			return
		}
		b := bytes.Join([][]byte{row, separator, row, tail}, nil)
		var source io.Reader = bytes.NewReader(b)
		if fragment {
			source = iotest.OneByteReader(source)
		}
		h := sha256.New()
		rowLimit := 1 + int(rows%6)
		got, err := scanInventory[receipt.Plan](source, h, int64(len(b))+int64(extra), rowLimit)
		// Compare with an independent, non-streaming split. Decode owns
		// document validation. Only the final line ending is optional.
		lines := bytes.Split(bytes.TrimSuffix(b, []byte{'\n'}), []byte{'\n'})
		if extra < 0 || len(lines) > rowLimit {
			require.Error(t, err)
			require.Empty(t, got)
			return
		}
		for i, line := range lines {
			v, bad := receipt.Decode[receipt.Plan](bytes.NewReader(line))
			if bad != nil {
				require.Error(t, err)
				require.Empty(t, got)
				return
			}
			if err == nil {
				require.Greater(t, len(got), i)
				require.Equal(t, v, got[i])
			}
		}
		require.NoError(t, err)
		require.Len(t, got, len(lines))
		want := sha256.Sum256(b)
		require.Equal(t, want[:], h.Sum(nil))
	})
}

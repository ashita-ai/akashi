//go:build !lite

package search

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"testing"
	"testing/synctest"
	"time"

	"github.com/qdrant/go-client/qdrant"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type existingCollection struct {
	info     func(context.Context) (*qdrant.CollectionInfo, error)
	reads    int
	writes   []string
	writeErr error
}

func (*existingCollection) CollectionExists(context.Context, string) (bool, error) { return true, nil }
func (*existingCollection) CreateCollection(context.Context, *qdrant.CreateCollection) error {
	return errors.New("unexpected collection creation")
}
func (c *existingCollection) GetCollectionInfo(ctx context.Context, _ string) (*qdrant.CollectionInfo, error) {
	c.reads++
	return c.info(ctx)
}
func (c *existingCollection) CreateFieldIndex(_ context.Context, req *qdrant.CreateFieldIndexCollection) (*qdrant.UpdateResult, error) {
	c.writes = append(c.writes, req.GetFieldName())
	return nil, c.writeErr
}

func TestQdrantPayloadSchemaFallback(t *testing.T) {
	idx := &QdrantIndex{collection: "startup", logger: slog.New(slog.DiscardHandler)}
	for _, tc := range []struct {
		name  string
		info  *qdrant.CollectionInfo
		err   error
		count int
	}{
		{"metadata unavailable", nil, errors.New("not available"), 10},
		{"missing result", nil, nil, 10},
		{"missing schema", &qdrant.CollectionInfo{}, nil, 10},
		{"partial schema", &qdrant.CollectionInfo{PayloadSchema: map[string]*qdrant.PayloadSchemaInfo{
			"org_id":          nil,
			"agent_id":        {},
			"model":           {DataType: qdrant.PayloadSchemaType_Keyword},
			"valid_from_unix": {DataType: qdrant.PayloadSchemaType_Float},
		}}, nil, 8},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := &existingCollection{info: func(context.Context) (*qdrant.CollectionInfo, error) { return tc.info, tc.err }}
			require.NoError(t, idx.ensureCollection(t.Context(), c))
			assert.Equal(t, 1, c.reads)
			assert.Len(t, c.writes, tc.count)
			assert.Contains(t, c.writes, "org_id")
			assert.Contains(t, c.writes, "agent_id")
		})
	}
}

func TestQdrantPayloadSchemaMismatch(t *testing.T) {
	var log bytes.Buffer
	idx := &QdrantIndex{collection: "startup", logger: slog.New(slog.NewTextHandler(&log, nil))}
	c := &existingCollection{info: func(context.Context) (*qdrant.CollectionInfo, error) {
		return &qdrant.CollectionInfo{PayloadSchema: map[string]*qdrant.PayloadSchemaInfo{
			"org_id":   {DataType: qdrant.PayloadSchemaType_Keyword},
			"agent_id": {DataType: qdrant.PayloadSchemaType_Integer},
		}}, nil
	}, writeErr: errors.New("incompatible")}
	err := idx.ensureCollection(t.Context(), c)
	require.ErrorIs(t, err, c.writeErr)
	assert.ErrorContains(t, err, "agent_id")
	assert.Equal(t, []string{"agent_id"}, c.writes)
	assert.Contains(t, log.String(), "Integer")
	assert.Contains(t, log.String(), "Keyword")
}

func TestQdrantPayloadSchemaCancellation(t *testing.T) {
	idx := &QdrantIndex{collection: "startup", logger: slog.New(slog.DiscardHandler)}
	for _, before := range []bool{true, false} {
		ctx, cancel := context.WithCancel(t.Context())
		if before {
			cancel()
		}
		c := &existingCollection{info: func(context.Context) (*qdrant.CollectionInfo, error) {
			cancel()
			return nil, ctx.Err()
		}}
		err := idx.ensureCollection(ctx, c)
		cancel()
		require.ErrorIs(t, err, context.Canceled)
		assert.Empty(t, c.writes)
		if before {
			assert.Zero(t, c.reads)
		}
	}

	// A timeout of only the optional metadata call keeps the old write path.
	synctest.Test(t, func(t *testing.T) {
		c := &existingCollection{info: func(ctx context.Context) (*qdrant.CollectionInfo, error) {
			_, ok := ctx.Deadline()
			require.True(t, ok)
			<-ctx.Done()
			return nil, ctx.Err()
		}}
		start := time.Now()
		require.NoError(t, idx.ensureCollection(t.Context(), c))
		assert.LessOrEqual(t, time.Since(start), 3*time.Second)
		assert.Len(t, c.writes, 10)
	})
}

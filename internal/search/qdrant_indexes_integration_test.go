//go:build !lite && integration

package search

import (
	"context"
	"testing"
	"time"

	"github.com/qdrant/go-client/qdrant"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"

	"github.com/ashita-ai/akashi/internal/testutil/containers"
)

// Count requests sent to a disposable server. Collection metadata is
// asynchronous, so wait for actual readiness before simulating a restart.
type countingCollectionClient struct {
	*qdrant.Client
	reads  int
	writes []string
}

func (c *countingCollectionClient) GetCollectionInfo(ctx context.Context, name string) (*qdrant.CollectionInfo, error) {
	c.reads++
	return c.Client.GetCollectionInfo(ctx, name)
}

func (c *countingCollectionClient) CreateFieldIndex(ctx context.Context, req *qdrant.CreateFieldIndexCollection) (*qdrant.UpdateResult, error) {
	c.writes = append(c.writes, req.GetFieldName())
	return c.Client.CreateFieldIndex(ctx, req)
}

func TestQdrantEnsureCollectionRepairsMissingIndexes(t *testing.T) {
	ctx := t.Context()
	container, err := containers.Start(ctx, testcontainers.ContainerRequest{
		Image: "qdrant/qdrant:v1.16.2", ExposedPorts: []string{"6334/tcp"},
		WaitingFor: wait.ForListeningPort("6334/tcp"),
	})
	require.NoError(t, err)
	defer func() { require.NoError(t, container.Terminate(ctx)) }()
	endpoint, err := container.PortEndpoint(ctx, "6334/tcp", "http")
	require.NoError(t, err)
	idx, err := NewQdrantIndex(QdrantConfig{URL: endpoint, Collection: "startup", Dims: 8}, testLogger)
	require.NoError(t, err)
	defer func() { require.NoError(t, idx.Close()) }()

	run := func(stage string, reads int, fields []string) {
		t.Helper()
		client := &countingCollectionClient{Client: idx.client}
		require.NoError(t, idx.ensureCollection(ctx, client))
		t.Logf("%s metadata reads=%d field writes=%d", stage, client.reads, len(client.writes))
		assert.Equal(t, reads, client.reads)
		assert.ElementsMatch(t, fields, client.writes)
		require.Eventually(t, func() bool {
			info, err := idx.client.GetCollectionInfo(ctx, idx.collection)
			if err != nil {
				return false
			}
			schema := info.GetPayloadSchema()
			return len(schema) == 10 && schema["project"].GetDataType() == qdrant.PayloadSchemaType_Keyword &&
				schema["valid_from_unix"].GetDataType() == qdrant.PayloadSchemaType_Float
		}, 10*time.Second, 50*time.Millisecond)
	}
	run("cold", 0, []string{"org_id", "agent_id", "decision_type", "session_id", "tool", "model", "project", "confidence", "completeness_score", "valid_from_unix"})
	run("warm", 1, nil)
	missing := []string{"project", "valid_from_unix"}
	for _, field := range missing {
		_, err = idx.client.DeleteFieldIndex(ctx, &qdrant.DeleteFieldIndexCollection{
			CollectionName: idx.collection, FieldName: field, Wait: qdrant.PtrOf(true),
		})
		require.NoError(t, err)
	}
	run("partial", 1, missing)
	run("repaired", 1, nil)

	// Qdrant 1.16.2 can change the index type in response to a create
	// request. A mismatch still takes the original single-write path.
	_, err = idx.client.CreateFieldIndex(ctx, &qdrant.CreateFieldIndexCollection{
		CollectionName: idx.collection, FieldName: "project", Wait: qdrant.PtrOf(true),
		FieldType: qdrant.PtrOf(qdrant.FieldType_FieldTypeFloat),
	})
	require.NoError(t, err)
	run("mismatch", 1, []string{"project"})
}

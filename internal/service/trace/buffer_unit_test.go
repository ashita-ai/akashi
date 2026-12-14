package trace

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/ashita-ai/akashi/internal/model"
	"github.com/ashita-ai/akashi/internal/storage"
)

func TestBuffer_DrainWithoutStart_ReturnsImmediately(t *testing.T) {
	// Drain closes the real WAL, which may block in fsync on a busy disk.
	// A virtual deadline detects waiting on an unstarted loop without
	// turning disk or scheduler latency into a failure.
	synctest.Test(t, func(t *testing.T) {
		cfg := testWALConfig(t)
		wal, err := NewWAL(testLogger(), cfg)
		require.NoError(t, err)

		buf := NewBuffer(nil, testLogger(), 100, 50*time.Millisecond, wal)

		// Calling Drain without Start must return immediately (not hang on <-b.done),
		// even when passed context.Background() with no deadline.
		done := make(chan error, 1)
		go func() {
			done <- buf.Drain(context.Background())
		}()

		select {
		case drainErr := <-done:
			require.NoError(t, drainErr)
		case <-time.After(time.Second):
			t.Fatal("Drain() without Start() hung instead of returning immediately")
		}

		assert.True(t, buf.draining.Load(), "Drain without Start should mark buffer as draining")

		// WAL should have been closed cleanly.
		_, err = wal.Write(testEvents(1))
		require.Error(t, err, "WAL should be closed after Drain without Start")

		// Calling Drain a second time without Start must also be idempotent.
		require.NoError(t, buf.Drain(context.Background()))
	})
}

func TestBuffer_DoubleDrain_WithStartAndWAL(t *testing.T) {
	cfg := testWALConfig(t)
	cfg.SyncMode = "batch"
	cfg.SyncInterval = 5 * time.Millisecond
	wal, err := NewWAL(testLogger(), cfg)
	require.NoError(t, err)

	buf := NewBuffer(nil, testLogger(), 100, 50*time.Millisecond, wal)
	buf.Start(context.Background())

	drainCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	require.NoError(t, buf.Drain(drainCtx))
	require.NoError(t, buf.Drain(drainCtx), "second Drain must be idempotent and return nil")

	select {
	case <-buf.done:
	default:
		t.Fatal("flushLoop should have exited and closed b.done")
	}
}

func TestBuffer_AppendRejectsWhenDraining(t *testing.T) {
	buf := NewBuffer(nil, testLogger(), 100, 50*time.Millisecond, nil)
	require.NoError(t, buf.Drain(context.Background()))

	inputs := []model.EventInput{{EventType: model.EventToolCallCompleted}}
	events, err := buf.Append(context.Background(), uuid.New(), "agent", uuid.New(), inputs)
	require.ErrorIs(t, err, ErrBufferDraining)
	assert.Nil(t, events)
	assert.EqualValues(t, 1, buf.DroppedEvents())
}

func TestTrimBufferSlice_FullFlushReleasesBackingArrayAndZeroes(t *testing.T) {
	backing := make([]model.AgentEvent, 500)
	for i := range backing {
		backing[i] = model.AgentEvent{
			ID:      uuid.New(),
			AgentID: "agent-burst",
			Payload: map[string]any{"idx": i},
		}
	}

	// Keep a reference to the original backing array so we can inspect zeroing.
	original := backing

	trimmed := trimBufferSlice(backing, len(backing), 100)
	assert.Nil(t, trimmed, "full flush should return nil to release backing array")
	assert.Equal(t, 0, cap(trimmed))

	// Every slot in the original backing array must be zeroed so heap pointers
	// (maps, strings) can be garbage collected.
	for i := range original {
		assert.Empty(t, original[i].AgentID, "slot %d AgentID should be zeroed", i)
		assert.Nil(t, original[i].Payload, "slot %d Payload should be zeroed", i)
	}
}

func TestTrimBufferSlice_BurstCompaction(t *testing.T) {
	const maxSize = 100
	// Simulate a burst that grew capacity to 1000 (> 2*maxSize).
	backing := make([]model.AgentEvent, 1000)
	for i := range backing {
		backing[i] = model.AgentEvent{
			ID:          uuid.New(),
			SequenceNum: int64(i + 1),
			AgentID:     "burst-agent",
			Payload:     map[string]any{"seq": i + 1},
		}
	}
	original := backing

	// Flush 950 events, leaving 50 (< 1000/4 = 250).
	const flushed = 950
	rem := trimBufferSlice(backing, flushed, maxSize)

	require.Len(t, rem, 50)
	assert.Equal(t, 50, cap(rem), "capacity should compact after burst flush")
	assert.Equal(t, int64(951), rem[0].SequenceNum)
	assert.Equal(t, int64(1000), rem[49].SequenceNum)

	// Verify the entire original backing array was zeroed (both flushed prefix
	// and moved tail) so the old array retains no heap pointers.
	for i := range original {
		assert.Empty(t, original[i].AgentID, "old backing slot %d should be zeroed", i)
		assert.Nil(t, original[i].Payload, "old backing slot %d Payload should be zeroed", i)
	}
}

func TestTrimBufferSlice_ModeratePrefixZeroesWithoutCompacting(t *testing.T) {
	const maxSize = 100
	// Capacity 100 (<= 2*maxSize): should zero flushed prefix without reallocating.
	audits := make([]storage.MutationAuditEntry, 60, maxSize)
	for i := range audits {
		audits[i] = storage.MutationAuditEntry{
			RequestID: "req",
			AfterData: map[string]any{"i": i},
		}
	}
	original := audits

	rem := trimBufferSlice(audits, 20, maxSize)
	require.Len(t, rem, 40)
	assert.Equal(t, maxSize-20, cap(rem), "should reslice in place when capacity is within 2*maxSize")

	for i := range 20 {
		assert.Empty(t, original[i].RequestID, "flushed audit slot %d should be zeroed", i)
		assert.Nil(t, original[i].AfterData, "flushed audit slot %d AfterData should be zeroed", i)
	}
	assert.Equal(t, "req", rem[0].RequestID)
}

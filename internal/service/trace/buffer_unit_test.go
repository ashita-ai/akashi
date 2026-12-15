package trace

import (
	"context"
	"errors"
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

// Model the interval between the server committing a COPY and the client
// receiving its acknowledgement. Cancelling then can strand a committed
// prefix in the buffer. Replaying the same IDs fails on the primary key.
type committedBatchStore struct {
	eventStore
	committed chan struct{}
	ack       chan struct{}
	attempts  int
}

func (s *committedBatchStore) InsertEventsWithAudit(ctx context.Context, events []model.AgentEvent, _ []storage.MutationAuditEntry) (int64, error) {
	s.attempts++
	if s.attempts > 1 {
		return 0, errors.New("duplicate event ID")
	}
	close(s.committed)
	<-s.ack
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	return int64(len(events)), nil
}

func TestBufferShutdownDuringCommit(t *testing.T) {
	for _, trigger := range []string{"drain", "parent"} {
		t.Run(trigger, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				store := &committedBatchStore{committed: make(chan struct{}), ack: make(chan struct{})}
				buf := NewBuffer(store, testLogger(), 100, time.Second, nil)
				buf.events = testEvents(2)
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				buf.Start(ctx)
				<-store.committed
				done := make(chan error, 1)
				if trigger == "drain" {
					go func() {
						deadline, stop := context.WithTimeout(t.Context(), 2*time.Second)
						defer stop()
						done <- buf.Drain(deadline)
					}()
				} else {
					cancel()
				}
				synctest.Wait()
				close(store.ack)
				<-buf.done
				if trigger == "drain" {
					assert.NoError(t, <-done)
				}
				assert.Equal(t, 1, store.attempts)
				assert.Zero(t, buf.Len())
				assert.True(t, buf.draining.Load())
			})
		})
	}
}

func TestBufferLateAcknowledgement(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := &committedBatchStore{committed: make(chan struct{}), ack: make(chan struct{})}
		buf := NewBuffer(store, testLogger(), 100, time.Second, nil)
		buf.events = testEvents(2)
		buf.Start(t.Context())
		<-store.committed
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		assert.ErrorIs(t, buf.Drain(ctx), context.DeadlineExceeded)
		_, err := buf.Append(t.Context(), uuid.Nil, "new", uuid.Nil, []model.EventInput{{}})
		assert.ErrorIs(t, err, ErrBufferDraining)
		close(store.ack)
		assert.NoError(t, buf.Drain(t.Context()))
		assert.Equal(t, 1, store.attempts)
		assert.Zero(t, buf.Len())
	})
}

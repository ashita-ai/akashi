package auth

import (
	"context"
	"encoding/base64"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestArgon2Semaphore_BoundsConcurrency(t *testing.T) {
	const limit = 2
	const workers = 16

	origSem := argon2Sem
	origIDKey := argon2IDKey
	argon2Sem = make(chan struct{}, limit)

	var inFlight atomic.Int32
	var maxInFlight atomic.Int32

	argon2IDKey = func(password, salt []byte, timeCost, memory uint32, threads uint8, keyLen uint32) []byte {
		cur := inFlight.Add(1)
		for {
			prev := maxInFlight.Load()
			if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
				break
			}
		}
		time.Sleep(5 * time.Millisecond)
		inFlight.Add(-1)
		out := make([]byte, keyLen)
		copy(out, password)
		return out
	}
	t.Cleanup(func() {
		argon2Sem = origSem
		argon2IDKey = origIDKey
	})

	salt := base64.StdEncoding.EncodeToString(make([]byte, saltLen))
	expected := make([]byte, argonKeyLen)
	copy(expected, []byte("secret"))
	encoded := salt + "$" + base64.StdEncoding.EncodeToString(expected)

	var wg sync.WaitGroup
	for i := range workers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			switch idx % 3 {
			case 0:
				ok, err := VerifyAPIKey("secret", encoded)
				assert.NoError(t, err)
				assert.True(t, ok)
			case 1:
				DummyVerify()
			case 2:
				h, err := HashAPIKey("secret")
				assert.NoError(t, err)
				assert.NotEmpty(t, h)
			}
		}(i)
	}
	wg.Wait()

	assert.Equal(t, int32(0), inFlight.Load(), "all semaphore slots must be released")
	assert.LessOrEqual(t, maxInFlight.Load(), int32(limit), "concurrency must never exceed semaphore capacity")
	assert.Equal(t, int32(limit), maxInFlight.Load(), "semaphore should allow up to capacity concurrent calls")
}

func TestVerifyAPIKeyContext_CancelsWhileWaitingForSlot(t *testing.T) {
	origSem := argon2Sem
	origIDKey := argon2IDKey
	argon2Sem = make(chan struct{}, 1)

	started := make(chan struct{})
	release := make(chan struct{})
	argon2IDKey = func(password, salt []byte, timeCost, memory uint32, threads uint8, keyLen uint32) []byte {
		close(started)
		<-release
		return make([]byte, keyLen)
	}
	t.Cleanup(func() {
		argon2Sem = origSem
		argon2IDKey = origIDKey
	})

	salt := base64.StdEncoding.EncodeToString(make([]byte, saltLen))
	hash := base64.StdEncoding.EncodeToString(make([]byte, argonKeyLen))
	encoded := salt + "$" + hash

	// Occupy the single semaphore slot.
	done := make(chan struct{})
	go func() {
		defer close(done)
		DummyVerify()
	}()
	<-started

	// VerifyAPIKeyContext must abort promptly when context expires while waiting.
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()

	ok, err := VerifyAPIKeyContext(ctx, "any-key", encoded)
	require.Error(t, err)
	assert.False(t, ok)
	assert.ErrorIs(t, err, context.DeadlineExceeded)

	// DummyVerifyContext must also abort promptly when context is cancelled while waiting.
	ctx2, cancel2 := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel2()

	err = DummyVerifyContext(ctx2)
	require.Error(t, err)
	assert.ErrorIs(t, err, context.DeadlineExceeded)

	// Release holder and ensure goroutine finishes cleanly.
	close(release)
	<-done
	assert.Empty(t, argon2Sem, "semaphore slot must be released after completion")
}

func TestVerifyAPIKeyContext_PreCanceledContext(t *testing.T) {
	salt := base64.StdEncoding.EncodeToString(make([]byte, saltLen))
	hash := base64.StdEncoding.EncodeToString(make([]byte, argonKeyLen))
	encoded := salt + "$" + hash

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	ok, err := VerifyAPIKeyContext(ctx, "key", encoded)
	require.Error(t, err)
	assert.False(t, ok)
	assert.ErrorIs(t, err, context.Canceled)

	err = DummyVerifyContext(ctx)
	require.Error(t, err)
	assert.ErrorIs(t, err, context.Canceled)
}

func TestDefaultArgon2Concurrency(t *testing.T) {
	assert.Equal(t, defaultArgon2Concurrency, cap(argon2Sem))
}

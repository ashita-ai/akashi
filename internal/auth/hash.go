package auth

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"fmt"
	"strings"

	"golang.org/x/crypto/argon2"
)

const (
	argonTime    = 1
	argonMemory  = 64 * 1024 // 64 MB
	argonThreads = 4
	argonKeyLen  = 32
	saltLen      = 16

	// defaultArgon2Concurrency bounds the number of concurrent Argon2id
	// derivations to cap peak memory usage (8 * 64 MiB = 512 MiB) and
	// prevent memory-exhaustion DoS under concurrent unauthenticated traffic.
	defaultArgon2Concurrency = 8
)

// argon2Sem limits concurrent Argon2id operations across hashing and verification.
var argon2Sem = make(chan struct{}, defaultArgon2Concurrency)

// argon2IDKey wraps argon2.IDKey so internal tests can observe concurrency
// without allocating 64 MiB per goroutine.
var argon2IDKey = argon2.IDKey

func acquireArgon2Slot(ctx context.Context) (func(), error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	select {
	case argon2Sem <- struct{}{}:
		return func() { <-argon2Sem }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// HashAPIKey hashes an API key using Argon2id.
func HashAPIKey(apiKey string) (string, error) {
	salt := make([]byte, saltLen)
	if _, err := rand.Read(salt); err != nil {
		return "", fmt.Errorf("auth: generate salt: %w", err)
	}

	release, err := acquireArgon2Slot(context.Background())
	if err != nil {
		return "", fmt.Errorf("auth: acquire argon2 slot: %w", err)
	}
	defer release()

	hash := argon2IDKey([]byte(apiKey), salt, argonTime, argonMemory, argonThreads, argonKeyLen)

	encoded := fmt.Sprintf("%s$%s",
		base64.StdEncoding.EncodeToString(salt),
		base64.StdEncoding.EncodeToString(hash),
	)
	return encoded, nil
}

// DummyVerify performs an Argon2id hash with the same cost parameters as real
// verification. Call this on auth failure paths where no real hash was checked,
// so that response timing does not reveal whether an agent_id exists.
func DummyVerify() {
	_ = DummyVerifyContext(context.Background())
}

// DummyVerifyContext performs an Argon2id hash like DummyVerify while honoring
// ctx cancellation if waiting for an Argon2id concurrency slot.
func DummyVerifyContext(ctx context.Context) error {
	release, err := acquireArgon2Slot(ctx)
	if err != nil {
		return fmt.Errorf("auth: dummy verify: %w", err)
	}
	defer release()

	argon2IDKey([]byte("dummy"), make([]byte, saltLen), argonTime, argonMemory, argonThreads, argonKeyLen)
	return nil
}

// VerifyAPIKey checks an API key against an Argon2id hash.
func VerifyAPIKey(apiKey, encoded string) (bool, error) {
	return VerifyAPIKeyContext(context.Background(), apiKey, encoded)
}

// VerifyAPIKeyContext checks an API key against an Argon2id hash while honoring
// ctx cancellation if waiting for an Argon2id concurrency slot.
func VerifyAPIKeyContext(ctx context.Context, apiKey, encoded string) (bool, error) {
	parts := strings.SplitN(encoded, "$", 2)
	if len(parts) != 2 {
		return false, fmt.Errorf("auth: invalid hash format")
	}

	salt, err := base64.StdEncoding.DecodeString(parts[0])
	if err != nil {
		return false, fmt.Errorf("auth: decode salt: %w", err)
	}

	expectedHash, err := base64.StdEncoding.DecodeString(parts[1])
	if err != nil {
		return false, fmt.Errorf("auth: decode hash: %w", err)
	}

	release, err := acquireArgon2Slot(ctx)
	if err != nil {
		return false, fmt.Errorf("auth: verify api key: %w", err)
	}
	defer release()

	computedHash := argon2IDKey([]byte(apiKey), salt, argonTime, argonMemory, argonThreads, argonKeyLen)

	return subtle.ConstantTimeCompare(expectedHash, computedHash) == 1, nil
}

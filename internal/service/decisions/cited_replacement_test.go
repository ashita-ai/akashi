package decisions

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
)

func TestDeclaresReplacement(t *testing.T) {
	id := uuid.New()
	for _, text := range []string{
		"This decision supersedes the previous decision. Use polling.",
		"Replaces the cited decision: run on demand.",
		"This replaces the prior policy.",
		"Supersedes " + id.String(),
		"This supersedes decision " + id.String() + ".",
	} {
		assert.True(t, declaresReplacement(text, id), text)
	}
	for _, text := range []string{
		"This may replace the previous decision.",
		"Replaces the cited decision?",
		"This only partially supersedes the previous decision.",
		"This supersedes the previous decision for trial users.",
		"Consider whether this supersedes the cited decision.",
		"This decision replaces the previous decision if approved.",
		"This is replaced by the previous decision.",
		"Supersedes " + uuid.NewString(),
		"Replaces a dependency.",
	} {
		assert.False(t, declaresReplacement(text, id), text)
	}
}

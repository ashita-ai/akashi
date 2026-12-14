package main

import (
	"bytes"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
)

func TestCommandRejectsInvalidScopeBeforeConnecting(t *testing.T) {
	t.Setenv("AKASHI_DB_DSN", "")
	base := []string{"-org", uuid.Nil.String(), "-projects", "core", "-out", "snapshot.json"}
	for _, args := range [][]string{
		{"-org", "bad"}, {"-projects", ""}, {"-projects", "core, * "}, {"-projects", "core,,audit"},
		{"-out", " "}, {"-floor", "NaN"}, {"-floor", "-1"}, {"-floor", "1.01"}, {"-k", "0"},
		{"-k", "1001"}, {"-k", "oops"}, {"leftover"}, {"-unknown"},
	} {
		var stderr bytes.Buffer
		assert.Equal(t, 2, command(append(base, args...), &stderr), args)
		assert.NotEmpty(t, stderr.String())
		assert.NotContains(t, stderr.String(), "AKASHI_DB_DSN")
	}
	var stderr bytes.Buffer
	assert.Equal(t, 0, command([]string{"-h"}, &stderr))
	assert.Contains(t, stderr.String(), "-projects")
}

func TestCommandRedactsConnectionFailure(t *testing.T) {
	for _, dsn := range []string{"", "postgres://operator:private-pass@localhost:bad-port/test"} {
		t.Setenv("AKASHI_DB_DSN", dsn)
		var stderr bytes.Buffer
		args := []string{"-org", uuid.Nil.String(), "-projects", "core, audit ", "-out", "snapshot.json"}
		assert.Equal(t, 1, command(args, &stderr))
		assert.NotEmpty(t, stderr.String())
		assert.NotContains(t, stderr.String(), "private-pass")
	}
}

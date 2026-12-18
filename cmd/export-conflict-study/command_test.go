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
		{"-queue-from", "2024-03-01T00:00:00Z"}, {"-queue-seed", "x"}, {"-queue-size", "200"},
		{"-queue-from", "2024-03-01T00:00:00Z", "-queue-until", "2024-03-01T00:00:00Z", "-queue-seed", "x"},
		{"-queue-from", "2024-03-01T00:00:00Z", "-queue-until", "2024-04-01T00:00:00Z", "-queue-seed", "x", "-historical"},
		{"-queue-from", "2024-03-01T00:00:00Z", "-queue-until", "2024-04-01T00:00:00Z", "-queue-seed", "x", "-queue-size", "0"},
		{"-k", "1001"}, {"-k", "oops"}, {"leftover"}, {"-unknown"},
	} {
		var stderr bytes.Buffer
		assert.Equal(t, 2, command(append(base, args...), &stderr), args)
		assert.NotEmpty(t, stderr.String())
		assert.NotContains(t, stderr.String(), "AKASHI_DB_DSN")
	}
	queue := []string{"-queue-from", "2024-03-01T00:00:00Z", "-queue-until", "2024-04-01T00:00:00Z", "-queue-seed", "x"}
	for _, extra := range [][]string{
		{"-queue-size", "2001"}, {"-queue-seed", " "}, {"-k", "20"}, {"-floor", "0.70"},
		{"-queue-from", "2024-03-01T00:00:00.0000001Z"}, {"-queue-until", "2024-03-01T01:00:00+01:00"},
	} {
		var diag bytes.Buffer
		args := append([]string{}, base...)
		args = append(args, queue...)
		assert.Equal(t, 2, command(append(args, extra...), &diag), extra)
		assert.Contains(t, diag.String(), "queue audit")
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

package main

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func initTempGitRepo(t *testing.T, remote string) string {
	t.Helper()
	dir := t.TempDir()
	runGit := func(args ...string) {
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, "git %v failed: %s", args, string(out))
	}
	runGit("init", "-q")
	if remote != "" {
		runGit("remote", "add", "origin", remote)
	}
	return dir
}

func createFakeBinary(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "akashi-local")
	require.NoError(t, os.WriteFile(path, []byte("#!/bin/sh\n"), 0o600))
	return path
}

func TestInitAndDoctorRoundTrip(t *testing.T) {
	repo := initTempGitRepo(t, "git@github.com:ashita-ai/demo-app.git")
	home := t.TempDir()
	dbPath := filepath.Join(home, ".akashi", "local.db")
	fakeBin := createFakeBinary(t)

	// 1. Dry-run leaves disk untouched.
	var out, errBuf bytes.Buffer
	code := dispatch([]string{
		"init", "--dry-run", "--cwd", repo, "--home", home, "--db", dbPath, "--binary", fakeBin,
	}, &out, &errBuf)
	require.Equal(t, 0, code, errBuf.String())
	assert.Contains(t, out.String(), "project: demo-app")
	assert.Contains(t, out.String(), "Dry run complete")
	assert.NoFileExists(t, filepath.Join(repo, ".mcp.json"))
	assert.NoFileExists(t, dbPath)

	// 2. Real init writes .mcp.json, creates SQLite DB, and runs round-trip check.
	out.Reset()
	errBuf.Reset()
	code = dispatch([]string{
		"init", "--cwd", repo, "--home", home, "--db", dbPath, "--binary", fakeBin,
	}, &out, &errBuf)
	require.Equal(t, 0, code, errBuf.String())
	assert.Contains(t, out.String(), "[claude] created")
	assert.Contains(t, out.String(), "[sqlite] ready")
	assert.FileExists(t, filepath.Join(repo, ".mcp.json"))
	assert.FileExists(t, dbPath)

	// 3. Re-running init is idempotent.
	out.Reset()
	errBuf.Reset()
	code = dispatch([]string{
		"init", "--cwd", repo, "--home", home, "--db", dbPath, "--binary", fakeBin,
	}, &out, &errBuf)
	require.Equal(t, 0, code, errBuf.String())
	assert.Contains(t, out.String(), "already configured")

	// 4. Doctor passes with OK across project, sqlite, and mcp.
	out.Reset()
	errBuf.Reset()
	code = dispatch([]string{
		"doctor", "--cwd", repo, "--home", home, "--db", dbPath,
	}, &out, &errBuf)
	require.Equal(t, 0, code, errBuf.String())
	assert.Contains(t, out.String(), "[OK  ] project")
	assert.Contains(t, out.String(), "demo-app")
	assert.Contains(t, out.String(), "[OK  ] sqlite")
	assert.Contains(t, out.String(), "[OK  ] mcp")
}

func TestInitPreservesExistingMCPServersAndBacksUp(t *testing.T) {
	repo := initTempGitRepo(t, "")
	home := t.TempDir()
	dbPath := filepath.Join(home, "local.db")
	fakeBin := createFakeBinary(t)

	mcpPath := filepath.Join(repo, ".mcp.json")
	original := `{"mcpServers":{"other":{"command":"/usr/bin/other","args":["--stdio"]}}}` + "\n"
	require.NoError(t, os.WriteFile(mcpPath, []byte(original), 0o600))

	var out, errBuf bytes.Buffer
	code := dispatch([]string{
		"init", "--cwd", repo, "--home", home, "--db", dbPath, "--binary", fakeBin,
	}, &out, &errBuf)
	require.Equal(t, 0, code, errBuf.String())
	assert.Contains(t, out.String(), "updated (backup at .mcp.json.bak)")

	backup, err := os.ReadFile(mcpPath + ".bak") // #nosec G304 -- temp test file
	require.NoError(t, err)
	assert.Equal(t, original, string(backup))

	var parsed map[string]any
	data, err := os.ReadFile(mcpPath) // #nosec G304 -- temp test file
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(data, &parsed))
	servers := parsed["mcpServers"].(map[string]any)
	assert.Contains(t, servers, "other")
	assert.Contains(t, servers, "akashi")
}

func TestInitCursorAndUserScope(t *testing.T) {
	repo := initTempGitRepo(t, "")
	home := t.TempDir()
	dbPath := filepath.Join(home, "local.db")
	fakeBin := createFakeBinary(t)

	var out, errBuf bytes.Buffer
	code := dispatch([]string{
		"init", "--client", "cursor", "--cwd", repo, "--home", home, "--db", dbPath, "--binary", fakeBin,
	}, &out, &errBuf)
	require.Equal(t, 0, code, errBuf.String())
	assert.FileExists(t, filepath.Join(repo, ".cursor", "mcp.json"))

	out.Reset()
	errBuf.Reset()
	code = dispatch([]string{
		"init", "--client", "claude", "--scope", "user", "--cwd", repo, "--home", home, "--db", dbPath, "--binary", fakeBin,
	}, &out, &errBuf)
	require.Equal(t, 0, code, errBuf.String())
	assert.FileExists(t, filepath.Join(home, ".claude.json"))
}

func TestDoctorFailsOnBrokenMCPBinaryPath(t *testing.T) {
	repo := initTempGitRepo(t, "")
	home := t.TempDir()
	dbPath := filepath.Join(home, "local.db")
	broken := `{"mcpServers":{"akashi":{"command":"/nonexistent/akashi-local","args":[]}}}`
	require.NoError(t, os.WriteFile(filepath.Join(repo, ".mcp.json"), []byte(broken), 0o600))

	var out, errBuf bytes.Buffer
	code := dispatch([]string{"doctor", "--cwd", repo, "--home", home, "--db", dbPath}, &out, &errBuf)
	assert.Equal(t, 1, code)
	assert.Contains(t, out.String(), "[FAIL] mcp")
	assert.Contains(t, out.String(), "registered command not found")
}

func TestDispatchVersionHelpAndUnknown(t *testing.T) {
	var out, errBuf bytes.Buffer
	assert.Equal(t, 0, dispatch([]string{"version"}, &out, &errBuf))
	assert.Contains(t, out.String(), "akashi-local")

	out.Reset()
	assert.Equal(t, 0, dispatch([]string{"--help"}, &out, &errBuf))
	assert.Contains(t, out.String(), "akashi-local init")

	out.Reset()
	errBuf.Reset()
	assert.Equal(t, 2, dispatch([]string{"bogus"}, &out, &errBuf))
	assert.Contains(t, errBuf.String(), `unknown command "bogus"`)
}

func TestInitAndDoctorEdgeCases(t *testing.T) {
	home := t.TempDir()
	nonGit := t.TempDir()
	fakeBin := createFakeBinary(t)

	// Invalid flags and help exits.
	var out, errBuf bytes.Buffer
	assert.Equal(t, 0, dispatch([]string{"init", "-h"}, &out, &errBuf))
	assert.Equal(t, 0, dispatch([]string{"doctor", "-h"}, &out, &errBuf))
	assert.Equal(t, 2, dispatch([]string{"init", "--client", "bogus"}, &out, &errBuf))
	assert.Equal(t, 2, dispatch([]string{"init", "--scope", "bogus"}, &out, &errBuf))
	assert.Equal(t, 2, dispatch([]string{"init", "--unknown-flag"}, &out, &errBuf))
	assert.Equal(t, 2, dispatch([]string{"doctor", "--unknown-flag"}, &out, &errBuf))

	// Auto-detects .cursor in project and user scopes.
	require.NoError(t, os.MkdirAll(filepath.Join(nonGit, ".cursor"), 0o750))
	require.NoError(t, os.MkdirAll(filepath.Join(home, ".cursor"), 0o750))
	out.Reset()
	errBuf.Reset()
	code := dispatch([]string{
		"init", "--cwd", nonGit, "--home", home, "--binary", fakeBin,
	}, &out, &errBuf)
	require.Equal(t, 0, code, errBuf.String())
	assert.Contains(t, out.String(), "project: none detected")
	assert.FileExists(t, filepath.Join(nonGit, ".mcp.json"))
	assert.FileExists(t, filepath.Join(nonGit, ".cursor", "mcp.json"))
	assert.FileExists(t, filepath.Join(home, ".akashi", "local.db"))

	// Dry-run update on existing config with AKASHI_DB_PATH env.
	t.Setenv("AKASHI_DB_PATH", filepath.Join(home, "custom.db"))
	out.Reset()
	errBuf.Reset()
	code = dispatch([]string{
		"init", "--dry-run", "--scope", "user", "--cwd", nonGit, "--home", home, "--binary", fakeBin,
	}, &out, &errBuf)
	require.Equal(t, 0, code, errBuf.String())
	assert.Contains(t, out.String(), "claude-user")
	assert.Contains(t, out.String(), "cursor-user")

	// User cursor explicit init.
	out.Reset()
	errBuf.Reset()
	code = dispatch([]string{
		"init", "--client", "cursor", "--scope", "user", "--cwd", nonGit, "--home", home, "--binary", fakeBin,
	}, &out, &errBuf)
	require.Equal(t, 0, code, errBuf.String())
	assert.FileExists(t, filepath.Join(home, ".cursor", "mcp.json"))

	// Invalid JSON and non-object mcpServers fail cleanly.
	badDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(badDir, ".mcp.json"), []byte("{not json"), 0o600))
	out.Reset()
	errBuf.Reset()
	assert.Equal(t, 1, dispatch([]string{"init", "--cwd", badDir, "--home", home, "--binary", fakeBin}, &out, &errBuf))
	assert.Contains(t, errBuf.String(), "invalid JSON")

	require.NoError(t, os.WriteFile(filepath.Join(badDir, ".mcp.json"), []byte(`{"mcpServers":"nope"}`), 0o600))
	out.Reset()
	errBuf.Reset()
	assert.Equal(t, 1, dispatch([]string{"init", "--cwd", badDir, "--home", home, "--binary", fakeBin}, &out, &errBuf))
	assert.Contains(t, errBuf.String(), "expected object for mcpServers")

	// Doctor checks: non-git, missing DB, installed hook with AKASHI_HOOK_SCOPE, broken MCP entries.
	hookDir := filepath.Join(home, ".claude", "hooks")
	require.NoError(t, os.MkdirAll(hookDir, 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(hookDir, "akashi-hook.sh"), []byte("#!/bin/sh\n"), 0o600))
	t.Setenv("AKASHI_HOOK_SCOPE", "high-signal")
	t.Setenv("AKASHI_DB_PATH", "")

	emptyDir := t.TempDir()
	freshHome := t.TempDir()
	out.Reset()
	errBuf.Reset()
	assert.Equal(t, 0, dispatch([]string{"doctor", "--cwd", emptyDir, "--home", freshHome}, &out, &errBuf))
	assert.Contains(t, out.String(), "[WARN] project")
	assert.Contains(t, out.String(), "[WARN] sqlite")
	assert.Contains(t, out.String(), "[WARN] mcp")

	// Doctor fails on invalid JSON, empty command, and missing PATH command.
	require.NoError(t, os.WriteFile(filepath.Join(emptyDir, ".mcp.json"), []byte("{bad"), 0o600))
	out.Reset()
	assert.Equal(t, 1, dispatch([]string{"doctor", "--cwd", emptyDir, "--home", home}, &out, &errBuf))
	assert.Contains(t, out.String(), "[FAIL] mcp")
	assert.Contains(t, out.String(), "AKASHI_HOOK_SCOPE=high-signal")

	require.NoError(t, os.WriteFile(filepath.Join(emptyDir, ".mcp.json"), []byte(`{"mcpServers":{"akashi":{"command":""}}}`), 0o600))
	out.Reset()
	assert.Equal(t, 1, dispatch([]string{"doctor", "--cwd", emptyDir, "--home", freshHome}, &out, &errBuf))
	assert.Contains(t, out.String(), "empty command")

	require.NoError(t, os.WriteFile(filepath.Join(emptyDir, ".mcp.json"), []byte(`{"mcpServers":{"akashi":{"command":"definitely-missing-akashi-bin"}}}`), 0o600))
	out.Reset()
	assert.Equal(t, 1, dispatch([]string{"doctor", "--cwd", emptyDir, "--home", freshHome}, &out, &errBuf))
	assert.Contains(t, out.String(), "not in PATH")
}

func TestParseLogLevelNames(t *testing.T) {
	assert.Equal(t, "DEBUG", parseLogLevel("debug").String())
	assert.Equal(t, "WARN", parseLogLevel("warning").String())
	assert.Equal(t, "ERROR", parseLogLevel("ERROR").String())
	assert.Equal(t, "INFO", parseLogLevel("info").String())
}

func TestDoctorProbesHTTPServer(t *testing.T) {
	healthy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/health", r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":{"status":"healthy","version":"abc1234"}}`))
	}))
	defer healthy.Close()

	unhealthy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer unhealthy.Close()

	repo := initTempGitRepo(t, "")
	home := t.TempDir()

	t.Setenv("AKASHI_URL", healthy.URL)
	var out, errBuf bytes.Buffer
	assert.Equal(t, 0, dispatch([]string{"doctor", "--cwd", repo, "--home", home}, &out, &errBuf))
	assert.Contains(t, out.String(), "[OK  ] server")
	assert.Contains(t, out.String(), "healthy, version abc1234")

	t.Setenv("AKASHI_URL", unhealthy.URL)
	out.Reset()
	assert.Equal(t, 0, dispatch([]string{"doctor", "--cwd", repo, "--home", home}, &out, &errBuf))
	assert.Contains(t, out.String(), "[WARN] server")
	assert.Contains(t, out.String(), "HTTP 503")

	t.Setenv("AKASHI_URL", "ftp://invalid")
	out.Reset()
	assert.Equal(t, 0, dispatch([]string{"doctor", "--cwd", repo, "--home", home}, &out, &errBuf))
	assert.Contains(t, out.String(), "invalid AKASHI_URL")
}

func TestDoctorReportsHookScopeKeyAndPauseFile(t *testing.T) {
	repo := initTempGitRepo(t, "")
	home := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(home, ".claude", "hooks"), 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(home, ".claude", "hooks", "akashi-hook.sh"), []byte("#!/bin/sh\n"), 0o600))
	require.NoError(t, os.MkdirAll(filepath.Join(home, ".akashi"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(home, ".akashi", "hook-scope"), []byte("high-signal\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(home, ".akashi", "hooks.key"), []byte("dummy-test-key"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(home, ".akashi", "paused"), []byte(""), 0o600))

	t.Setenv("AKASHI_HOOK_SCOPE", "")
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(home, ".claude"))
	t.Setenv("AKASHI_URL", "http://127.0.0.1:1")

	var out, errBuf bytes.Buffer
	assert.Equal(t, 0, dispatch([]string{"doctor", "--cwd", repo, "--home", home}, &out, &errBuf))
	assert.Contains(t, out.String(), "scope=high-signal (~/.akashi/hook-scope)")
	assert.Contains(t, out.String(), "hooks.key configured")
	assert.Contains(t, out.String(), "[WARN] hooks      paused by")
	assert.NotContains(t, out.String(), "dummy-test-key")
}

func TestDoctorAcceptsHTTPMCPRegistrations(t *testing.T) {
	repo := initTempGitRepo(t, "")
	home := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(repo, ".cursor"), 0o750))
	require.NoError(t, os.WriteFile(
		filepath.Join(repo, ".cursor", "mcp.json"),
		[]byte(`{"mcpServers":{"akashi":{"url":"http://localhost:8080/mcp?token=secret-value"}}}`),
		0o600,
	))
	require.NoError(t, os.WriteFile(
		filepath.Join(home, ".claude.json"),
		[]byte(`{"mcpServers":{"akashi":{"type":"http","serverUrl":"https://akashi.example.com/mcp"}}}`),
		0o600,
	))

	var out, errBuf bytes.Buffer
	assert.Equal(t, 0, dispatch([]string{"doctor", "--cwd", repo, "--home", home}, &out, &errBuf))
	assert.Contains(t, out.String(), "[OK  ] mcp        cursor-project")
	assert.Contains(t, out.String(), "http://localhost:8080/mcp (http)")
	assert.Contains(t, out.String(), "https://akashi.example.com/mcp (http)")
	assert.NotContains(t, out.String(), "secret-value")
}

// A diagnostic on an old file must never perform an upgrade or register a client.
func TestDoctorLeavesExistingDatabaseAlone(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "legacy.db")
	raw, err := sql.Open("sqlite", path)
	require.NoError(t, err)
	_, err = raw.Exec("CREATE TABLE previous(id TEXT)")
	require.NoError(t, err)
	require.NoError(t, raw.Close())
	read := func() []byte {
		b, err := os.ReadFile(path) // #nosec G304 -- file in t.TempDir
		require.NoError(t, err)
		return b
	}
	before := read()
	var out, stderr bytes.Buffer
	code := dispatch([]string{"doctor", "--cwd", dir, "--home", dir, "--db", path}, &out, &stderr)
	assert.Equal(t, 1, code)
	assert.Contains(t, out.String(), "schema version 0")
	assert.True(t, bytes.Equal(before, read()), "doctor modified the file")
	assert.NoFileExists(t, filepath.Join(dir, ".mcp.json"))
}

func TestInitKeepsRelativeDBPathAcrossClientWorkingDirectories(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	repo := t.TempDir()
	home := t.TempDir()
	var out, stderr bytes.Buffer
	code := dispatch([]string{"init", "--cwd", repo, "--home", home, "--db", "local.db", "--binary", createFakeBinary(t)}, &out, &stderr)
	require.Equal(t, 0, code, stderr.String())
	b, err := os.ReadFile(filepath.Join(repo, ".mcp.json")) // #nosec G304 -- file in t.TempDir
	require.NoError(t, err)
	wd, err := os.Getwd()
	require.NoError(t, err)
	var config struct {
		Servers map[string]struct{ Env map[string]string } `json:"mcpServers"`
	}
	require.NoError(t, json.Unmarshal(b, &config))
	assert.Equal(t, filepath.Join(wd, "local.db"), config.Servers["akashi"].Env["AKASHI_DB_PATH"])
}

func TestInitDoesNotRegisterUnusableDatabase(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "not-a-db")
	require.NoError(t, os.WriteFile(path, []byte("unrecognized data"), 0600))
	var out, stderr bytes.Buffer
	code := dispatch([]string{"init", "--cwd", dir, "--home", dir, "--db", path, "--binary", createFakeBinary(t)}, &out, &stderr)
	assert.Equal(t, 1, code)
	assert.NoFileExists(t, filepath.Join(dir, ".mcp.json"))
}

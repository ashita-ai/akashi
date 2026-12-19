package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/ashita-ai/akashi/internal/model"
)

// makeTestGitRepo creates a temporary git repository with a fake origin remote.
// Returns the directory path. Skips the test if git is not available.
func makeTestGitRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if out, err := exec.Command("git", "-C", dir, "init").CombinedOutput(); err != nil { //nolint:gosec
		t.Skipf("git unavailable: %s", out)
	}
	if out, err := exec.Command("git", "-C", dir, "remote", "add", "origin", "https://github.com/test/test-repo.git").CombinedOutput(); err != nil { //nolint:gosec
		t.Skipf("git remote add failed: %s", out)
	}
	return dir
}

// makeTestGitRepoOnBranch creates a temporary git repository whose current
// branch is the given name. Uses `git symbolic-ref` on an unborn HEAD so it
// works on any git version without needing an initial commit.
func makeTestGitRepoOnBranch(t *testing.T, branch string) string {
	t.Helper()
	dir := makeTestGitRepo(t)
	if out, err := exec.Command("git", "-C", dir, "symbolic-ref", "HEAD", "refs/heads/"+branch).CombinedOutput(); err != nil { //nolint:gosec
		t.Skipf("git symbolic-ref failed: %s", out)
	}
	return dir
}

func TestHookCheckStore(t *testing.T) {
	t.Run("empty store returns false", func(t *testing.T) {
		s := newHookCheckStore()
		assert.False(t, s.IsRecent("any-agent"))
	})

	t.Run("record makes IsRecent true for same agent", func(t *testing.T) {
		s := newHookCheckStore()
		s.Record("agent-a")
		assert.True(t, s.IsRecent("agent-a"))
	})

	t.Run("record does not unlock different agent", func(t *testing.T) {
		s := newHookCheckStore()
		s.Record("agent-a")
		assert.False(t, s.IsRecent("agent-b"), "agent-b should not be unlocked by agent-a's check")
	})

	t.Run("IsAnyRecent returns true when any agent checked", func(t *testing.T) {
		s := newHookCheckStore()
		assert.False(t, s.IsAnyRecent())
		s.Record("agent-a")
		assert.True(t, s.IsAnyRecent())
	})

	t.Run("expired check returns false", func(t *testing.T) {
		s := newHookCheckStore()
		s.mu.Lock()
		s.checks["old-agent"] = time.Now().Add(-(hookCheckTTL + time.Second))
		s.mu.Unlock()
		assert.False(t, s.IsRecent("old-agent"))
		assert.False(t, s.IsAnyRecent())
	})

	t.Run("cleanup evicts expired entries", func(t *testing.T) {
		s := newHookCheckStore()
		s.Record("fresh-agent")
		s.mu.Lock()
		s.checks["stale-agent"] = time.Now().Add(-(hookCheckTTL + time.Second))
		s.mu.Unlock()
		s.Cleanup()
		s.mu.RLock()
		_, staleExists := s.checks["stale-agent"]
		_, freshExists := s.checks["fresh-agent"]
		s.mu.RUnlock()
		assert.False(t, staleExists, "stale entry should be evicted")
		assert.True(t, freshExists, "fresh entry should survive cleanup")
	})

	t.Run("cleanup on empty store is safe", func(t *testing.T) {
		s := newHookCheckStore()
		s.Cleanup() // must not panic
		assert.False(t, s.IsAnyRecent())
	})

	t.Run("empty agent_id is ignored by Record", func(t *testing.T) {
		// Recording with agent_id="" is a no-op to prevent a single "" entry
		// from satisfying IsAnyRecent for all legacy callers.
		s := newHookCheckStore()
		s.Record("")
		assert.False(t, s.IsRecent(""))
		assert.False(t, s.IsAnyRecent())
	})
}

func TestLocalhostOnly(t *testing.T) {
	inner := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})

	t.Run("localhost IPv4 allowed", func(t *testing.T) {
		handler := localhostOnly("", false, inner)
		rec := httptest.NewRecorder()
		req := httptest.NewRequest("POST", "/hooks/session-start", nil)
		req.RemoteAddr = "127.0.0.1:54321"
		handler.ServeHTTP(rec, req)
		assert.Equal(t, http.StatusOK, rec.Code)
	})

	t.Run("localhost IPv6 allowed", func(t *testing.T) {
		handler := localhostOnly("", false, inner)
		rec := httptest.NewRecorder()
		req := httptest.NewRequest("POST", "/hooks/session-start", nil)
		req.RemoteAddr = "[::1]:54321"
		handler.ServeHTTP(rec, req)
		assert.Equal(t, http.StatusOK, rec.Code)
	})

	t.Run("remote IP rejected without key", func(t *testing.T) {
		handler := localhostOnly("", false, inner)
		rec := httptest.NewRecorder()
		req := httptest.NewRequest("POST", "/hooks/session-start", nil)
		req.RemoteAddr = "192.168.1.1:54321"
		handler.ServeHTTP(rec, req)
		assert.Equal(t, http.StatusForbidden, rec.Code)
	})

	t.Run("remote IP allowed with valid key", func(t *testing.T) {
		handler := localhostOnly("secret-key", false, inner)
		rec := httptest.NewRecorder()
		req := httptest.NewRequest("POST", "/hooks/session-start", nil)
		req.RemoteAddr = "192.168.1.1:54321"
		req.Header.Set("X-Akashi-Hook-Key", "secret-key")
		handler.ServeHTTP(rec, req)
		assert.Equal(t, http.StatusOK, rec.Code)
	})

	t.Run("remote IP rejected with wrong key", func(t *testing.T) {
		handler := localhostOnly("secret-key", false, inner)
		rec := httptest.NewRecorder()
		req := httptest.NewRequest("POST", "/hooks/session-start", nil)
		req.RemoteAddr = "192.168.1.1:54321"
		req.Header.Set("X-Akashi-Hook-Key", "wrong-key")
		handler.ServeHTTP(rec, req)
		assert.Equal(t, http.StatusForbidden, rec.Code)
	})

	t.Run("empty header rejected even when key is configured", func(t *testing.T) {
		// Ensures constant-time compare of empty vs non-empty returns false,
		// not a length-mismatch short-circuit leak.
		handler := localhostOnly("secret-key", false, inner)
		rec := httptest.NewRecorder()
		req := httptest.NewRequest("POST", "/hooks/session-start", nil)
		req.RemoteAddr = "192.168.1.1:54321"
		// No X-Akashi-Hook-Key header set.
		handler.ServeHTTP(rec, req)
		assert.Equal(t, http.StatusForbidden, rec.Code)
	})

	t.Run("loopback proxy forwarding remote IP rejected when trustProxy is true", func(t *testing.T) {
		handler := localhostOnly("secret-key", true, inner)
		rec := httptest.NewRecorder()
		req := httptest.NewRequest("POST", "/hooks/session-start", nil)
		req.RemoteAddr = "127.0.0.1:54321"
		req.Header.Set("X-Forwarded-For", "203.0.113.10")
		handler.ServeHTTP(rec, req)
		assert.Equal(t, http.StatusForbidden, rec.Code)
	})

	t.Run("loopback proxy forwarding remote IP allowed with valid key when trustProxy is true", func(t *testing.T) {
		handler := localhostOnly("secret-key", true, inner)
		rec := httptest.NewRecorder()
		req := httptest.NewRequest("POST", "/hooks/session-start", nil)
		req.RemoteAddr = "127.0.0.1:54321"
		req.Header.Set("X-Forwarded-For", "203.0.113.10")
		req.Header.Set("X-Akashi-Hook-Key", "secret-key")
		handler.ServeHTTP(rec, req)
		assert.Equal(t, http.StatusOK, rec.Code)
	})
}

func TestHandleHookPreToolUse_EditGate(t *testing.T) {
	t.Run("edit blocked without check", func(t *testing.T) {
		h := &Handlers{hookChecks: newHookCheckStore()}
		body := `{"session_id":"sess-1","agent_id":"agent-a","tool_name":"Edit","tool_input":{},"cwd":"/tmp"}`
		rec := httptest.NewRecorder()
		req := httptest.NewRequest("POST", "/hooks/pre-tool-use", strings.NewReader(body))
		h.HandleHookPreToolUse(rec, req)

		var resp hookResponse
		require.NoError(t, json.NewDecoder(rec.Body).Decode(&resp))
		require.NotNil(t, resp.HookSpecificOutput)
		assert.Equal(t, "deny", resp.HookSpecificOutput.PermissionDecision)
	})

	t.Run("edit allowed after check for same agent", func(t *testing.T) {
		h := &Handlers{hookChecks: newHookCheckStore()}
		h.hookChecks.Record("agent-a")
		body := `{"session_id":"sess-1","agent_id":"agent-a","tool_name":"Edit","tool_input":{},"cwd":"/tmp"}`
		rec := httptest.NewRecorder()
		req := httptest.NewRequest("POST", "/hooks/pre-tool-use", strings.NewReader(body))
		h.HandleHookPreToolUse(rec, req)

		var resp hookResponse
		require.NoError(t, json.NewDecoder(rec.Body).Decode(&resp))
		assert.True(t, resp.Continue)
		assert.True(t, resp.SuppressOutput)
	})

	t.Run("edit blocked for different agent even after another agent's check", func(t *testing.T) {
		h := &Handlers{hookChecks: newHookCheckStore()}
		h.hookChecks.Record("agent-a")
		body := `{"session_id":"sess-2","agent_id":"agent-b","tool_name":"Edit","tool_input":{},"cwd":"/tmp"}`
		rec := httptest.NewRecorder()
		req := httptest.NewRequest("POST", "/hooks/pre-tool-use", strings.NewReader(body))
		h.HandleHookPreToolUse(rec, req)

		var resp hookResponse
		require.NoError(t, json.NewDecoder(rec.Body).Decode(&resp))
		require.NotNil(t, resp.HookSpecificOutput)
		assert.Equal(t, "deny", resp.HookSpecificOutput.PermissionDecision)
	})

	t.Run("edit allowed via fallback when no agent_id in request", func(t *testing.T) {
		// Backwards compatibility: if hook script doesn't send agent_id,
		// falls back to IsAnyRecent.
		h := &Handlers{hookChecks: newHookCheckStore()}
		h.hookChecks.Record("agent-a")
		body := `{"session_id":"sess-1","tool_name":"Edit","tool_input":{},"cwd":"/tmp"}`
		rec := httptest.NewRecorder()
		req := httptest.NewRequest("POST", "/hooks/pre-tool-use", strings.NewReader(body))
		h.HandleHookPreToolUse(rec, req)

		var resp hookResponse
		require.NoError(t, json.NewDecoder(rec.Body).Decode(&resp))
		assert.True(t, resp.Continue)
		assert.True(t, resp.SuppressOutput)
	})

	t.Run("Write tool also gated per-agent", func(t *testing.T) {
		h := &Handlers{hookChecks: newHookCheckStore()}
		body := `{"session_id":"sess-new","agent_id":"agent-x","tool_name":"Write","tool_input":{},"cwd":"/tmp"}`
		rec := httptest.NewRecorder()
		req := httptest.NewRequest("POST", "/hooks/pre-tool-use", strings.NewReader(body))
		h.HandleHookPreToolUse(rec, req)

		var resp hookResponse
		require.NoError(t, json.NewDecoder(rec.Body).Decode(&resp))
		require.NotNil(t, resp.HookSpecificOutput)
		assert.Equal(t, "deny", resp.HookSpecificOutput.PermissionDecision)
	})

	t.Run("non-edit tool passes through", func(t *testing.T) {
		h := &Handlers{hookChecks: newHookCheckStore()}
		body := `{"session_id":"sess-1","tool_name":"Read","tool_input":{},"cwd":"/tmp"}`
		rec := httptest.NewRecorder()
		req := httptest.NewRequest("POST", "/hooks/pre-tool-use", strings.NewReader(body))
		h.HandleHookPreToolUse(rec, req)

		var resp hookResponse
		require.NoError(t, json.NewDecoder(rec.Body).Decode(&resp))
		assert.True(t, resp.Continue)
		assert.True(t, resp.SuppressOutput)
	})
}

func TestHandleHookPreToolUse_BashPassesThrough(t *testing.T) {
	// Bash is intentionally excluded from the PreToolUse matcher to avoid
	// firing on every shell command. Even if Bash somehow reaches the handler,
	// it should pass through since it's not an edit tool.
	h := &Handlers{
		hookChecks: newHookCheckStore(),
	}

	body := `{"session_id":"sess-1","tool_name":"Bash","tool_input":{"command":"git commit -m 'fix bug'"},"cwd":"/tmp"}`
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/hooks/pre-tool-use", strings.NewReader(body))
	h.HandleHookPreToolUse(rec, req)

	var resp hookResponse
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&resp))
	assert.True(t, resp.Continue)
	assert.True(t, resp.SuppressOutput)
}

func TestHandleHookPostToolUse_AkashiCheckMarker(t *testing.T) {
	h := &Handlers{
		hookChecks: newHookCheckStore(),
	}

	body := `{"session_id":"sess-1","agent_id":"agent-a","tool_name":"mcp__akashi__akashi_check","tool_input":{},"cwd":"/tmp"}`
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/hooks/post-tool-use", strings.NewReader(body))
	h.HandleHookPostToolUse(rec, req)

	assert.True(t, h.hookChecks.IsRecent("agent-a"))
	assert.False(t, h.hookChecks.IsRecent("agent-b"), "unrelated agent should not be marked")

	var resp hookResponse
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&resp))
	assert.True(t, resp.Continue)
	assert.True(t, resp.SuppressOutput)
}

func TestHandleHookPostToolUse_GitCommitSuggestsTrace(t *testing.T) {
	h := &Handlers{
		hookChecks: newHookCheckStore(),
		autoTrace:  false,
	}

	body := `{"session_id":"sess-1","tool_name":"Bash","tool_input":{"command":"git commit -m 'add feature'"},"cwd":"/tmp"}`
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/hooks/post-tool-use", strings.NewReader(body))
	h.HandleHookPostToolUse(rec, req)

	var resp hookResponse
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&resp))
	assert.True(t, resp.Continue)
	require.NotNil(t, resp.HookSpecificOutput)
	assert.Contains(t, resp.HookSpecificOutput.Message, "akashi_trace")
}

func TestHandleHookSessionStart_InvalidJSON(t *testing.T) {
	h := &Handlers{
		hookChecks: newHookCheckStore(),
	}

	rec := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/hooks/session-start", strings.NewReader("not json"))
	h.HandleHookSessionStart(rec, req)

	var resp hookResponse
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&resp))
	assert.True(t, resp.Continue)
}

func TestHelpers(t *testing.T) {
	t.Run("isEditTool", func(t *testing.T) {
		tests := []struct {
			name string
			want bool
		}{
			{"Edit", true},
			{"Write", true},
			{"MultiEdit", true},
			{"Read", false},
			{"Bash", false},
			{"edit", false},   // case-sensitive
			{"EDIT", false},   // case-sensitive
			{"", false},       // empty string
			{"Editor", false}, // partial match should not count
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				assert.Equal(t, tt.want, isEditTool(tt.name))
			})
		}
	})

	t.Run("isBashTool", func(t *testing.T) {
		tests := []struct {
			name string
			want bool
		}{
			{"Bash", true},
			{"bash", false}, // case-sensitive
			{"BashTool", false},
			{"", false},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				assert.Equal(t, tt.want, isBashTool(tt.name))
			})
		}
	})

	t.Run("isAkashiTool", func(t *testing.T) {
		tests := []struct {
			name string
			want bool
		}{
			{"mcp__akashi__akashi_check", true},
			{"mcp__akashi__akashi_trace", true},
			{"mcp__akashi__akashi_query", true},
			{"mcp__akashi__akashi_stats", true},
			{"mcp__akashi__", true}, // prefix match includes bare prefix
			{"Edit", false},
			{"mcp__other__tool", false},
			{"", false},
			{"MCP__AKASHI__check", false}, // case-sensitive
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				assert.Equal(t, tt.want, isAkashiTool(tt.name))
			})
		}
	})

	t.Run("isGitCommit", func(t *testing.T) {
		tests := []struct {
			name  string
			input map[string]any
			want  bool
		}{
			{"simple commit", map[string]any{"command": "git commit -m 'msg'"}, true},
			{"commit with extra spaces", map[string]any{"command": "git  commit --amend"}, true},
			{"commit in longer command", map[string]any{"command": "cd /tmp && git commit -m 'msg'"}, true},
			{"git status", map[string]any{"command": "git status"}, false},
			{"ls command", map[string]any{"command": "ls -la"}, false},
			{"no command key", map[string]any{"other": "git commit"}, false},
			{"empty command", map[string]any{"command": ""}, false},
			{"nil input", nil, false},
			{"empty input", map[string]any{}, false},
			{"command is not string", map[string]any{"command": 42}, false},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				assert.Equal(t, tt.want, isGitCommit(tt.input))
			})
		}
	})

	t.Run("extractCommand", func(t *testing.T) {
		tests := []struct {
			name  string
			input map[string]any
			want  string
		}{
			{"string command", map[string]any{"command": "git status"}, "git status"},
			{"missing key", map[string]any{"other": "value"}, ""},
			{"non-string value", map[string]any{"command": 42}, ""},
			{"nil input", nil, ""},
			{"empty map", map[string]any{}, ""},
			{"empty command", map[string]any{"command": ""}, ""},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				assert.Equal(t, tt.want, extractCommand(tt.input))
			})
		}
	})

	t.Run("extractCommitMessage", func(t *testing.T) {
		tests := []struct {
			name    string
			command string
			want    string
		}{
			{"single-quoted message", "git commit -m 'fix bug'", "fix bug"},
			{"double-quoted message", `git commit -m "add feature"`, "add feature"},
			{"with flags before -m", "git commit -a -m 'fix'", "fix"},
			{"first paragraph only", "git commit -m 'Fix the queue' -m 'Co-Authored-By: Simon <s@example.org>'", "Fix the queue"},
			{"body omitted", "git commit -m 'Queue\n\nReasoning'", "Queue"},
			{"apostrophe", "git commit -m \"Don't delay the queue\"", "Don't delay the queue"},
			{"stop at command boundary", "git commit --amend && other -m 'ignore'", ""},
			{"unquoted subject", "git commit -m subject -m 'ignore'", ""},
			{"amend without message", "git commit --amend", ""},
			{"no commit", "git status", ""},
			{"empty string", "", ""},
			{"message with spaces", "git commit -m 'fix the big bug'", "fix the big bug"},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				assert.Equal(t, tt.want, extractCommitMessage(tt.command))
			})
		}
	})

	t.Run("inferProjectFromCWD", func(t *testing.T) {
		tests := []struct {
			name string
			cwd  string
			want string
		}{
			// Non-git directories return empty — no basename fallback.
			{"non-git directory", "/home/user/myproject", ""},
			{"empty string", "", ""},
			{"root directory", "/", ""},
			{"nested non-git path", "/a/b/c/deep-project", ""},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				got := inferProjectFromCWD(tt.cwd)
				assert.Equal(t, tt.want, got)
			})
		}
	})

	t.Run("formatAge", func(t *testing.T) {
		tests := []struct {
			name     string
			duration time.Duration
			want     string
		}{
			{"zero", 0, "0s"},
			{"sub-second", 500 * time.Millisecond, "0s"},
			{"30 seconds", 30 * time.Second, "30s"},
			{"59 seconds", 59 * time.Second, "59s"},
			{"1 minute", time.Minute, "1m"},
			{"5 minutes", 5 * time.Minute, "5m"},
			{"59 minutes", 59 * time.Minute, "59m"},
			{"1 hour", time.Hour, "1h"},
			{"3 hours", 3 * time.Hour, "3h"},
			{"23 hours", 23 * time.Hour, "23h"},
			{"1 day", 24 * time.Hour, "1d"},
			{"2 days", 48 * time.Hour, "2d"},
			{"7 days", 7 * 24 * time.Hour, "7d"},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				assert.Equal(t, tt.want, formatAge(tt.duration))
			})
		}
	})

	t.Run("truncateHook", func(t *testing.T) {
		tests := []struct {
			name   string
			input  string
			maxLen int
			want   string
		}{
			{"under limit", "short", 10, "short"},
			{"at limit", "exact", 5, "exact"},
			{"over limit", "abcdefghij", 5, "abcde..."},
			{"empty string", "", 5, ""},
			{"max zero truncates everything", "hello", 0, "..."},
			{"single char limit", "hello", 1, "h..."},
			// Rune-safe: CJK characters are 3 bytes each but 1 rune.
			// "日本語テスト" = 6 runes. Truncating at 3 runes should give "日本語..."
			{"CJK rune-safe", "日本語テスト", 3, "日本語..."},
			// Emoji: 🎉 is 4 bytes but 1 rune.
			{"emoji rune-safe", "🎉🎊🎈🎆", 2, "🎉🎊..."},
			// Mixed ASCII and multi-byte.
			{"mixed ascii and CJK", "hi日本", 3, "hi日..."},
			// Under limit with multi-byte — should return original string.
			{"multi-byte under limit", "日本", 5, "日本"},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				assert.Equal(t, tt.want, truncateHook(tt.input, tt.maxLen))
			})
		}
	})
}

func TestHookCheckStore_EmptyProjects(t *testing.T) {
	t.Run("empty string project is ignored", func(t *testing.T) {
		s := newHookCheckStore()
		s.MarkProjectEmpty("")
		assert.False(t, s.IsProjectEmpty(""))
	})

	t.Run("mark and check", func(t *testing.T) {
		s := newHookCheckStore()
		s.MarkProjectEmpty("myproject")
		assert.True(t, s.IsProjectEmpty("myproject"))
		assert.False(t, s.IsProjectEmpty("other"))
	})

	t.Run("clear removes marker", func(t *testing.T) {
		s := newHookCheckStore()
		s.MarkProjectEmpty("myproject")
		s.ClearProjectEmpty("myproject")
		assert.False(t, s.IsProjectEmpty("myproject"))
	})

	t.Run("clear on non-existent project is safe", func(t *testing.T) {
		s := newHookCheckStore()
		s.ClearProjectEmpty("never-marked") // must not panic
		assert.False(t, s.IsProjectEmpty("never-marked"))
	})

	t.Run("clear empty string is safe", func(t *testing.T) {
		s := newHookCheckStore()
		s.ClearProjectEmpty("") // must not panic
	})

	t.Run("cleanup evicts expired empty-project entries", func(t *testing.T) {
		s := newHookCheckStore()
		s.mu.Lock()
		s.emptyProjects["stale"] = time.Now().Add(-hookCheckTTL - time.Second)
		s.emptyProjects["fresh"] = time.Now()
		s.mu.Unlock()

		s.Cleanup()

		assert.False(t, s.IsProjectEmpty("stale"), "expired entry should be evicted")
		assert.True(t, s.IsProjectEmpty("fresh"), "unexpired entry should survive")
	})

	t.Run("expired entry returns false from IsProjectEmpty", func(t *testing.T) {
		s := newHookCheckStore()
		s.mu.Lock()
		s.emptyProjects["old"] = time.Now().Add(-hookCheckTTL - time.Second)
		s.mu.Unlock()

		assert.False(t, s.IsProjectEmpty("old"), "entry past TTL should not count as empty")
	})
}

func TestHandleHookPreToolUse_EmptyProjectBypass(t *testing.T) {
	t.Run("edit allowed for empty project without check", func(t *testing.T) {
		dir := makeTestGitRepo(t)
		h := &Handlers{hookChecks: newHookCheckStore()}
		// Mark the project that the git repo resolves to as empty.
		project := inferProjectFromCWD(dir)
		require.NotEmpty(t, project, "test git repo should resolve to a project name")
		h.hookChecks.MarkProjectEmpty(project)

		body := fmt.Sprintf(`{"session_id":"sess-1","agent_id":"agent-a","tool_name":"Edit","tool_input":{},"cwd":%q}`, dir)
		rec := httptest.NewRecorder()
		req := httptest.NewRequest("POST", "/hooks/pre-tool-use", strings.NewReader(body))
		req.RemoteAddr = "127.0.0.1:54321"
		h.HandleHookPreToolUse(rec, req)

		var resp hookResponse
		require.NoError(t, json.NewDecoder(rec.Body).Decode(&resp))
		assert.True(t, resp.Continue, "edit should be allowed for empty project")
		assert.True(t, resp.SuppressOutput)
	})

	t.Run("edit still gated for non-empty project", func(t *testing.T) {
		dir := makeTestGitRepo(t)
		h := &Handlers{hookChecks: newHookCheckStore()}
		// Do NOT mark the project as empty — gate should still apply.
		body := fmt.Sprintf(`{"session_id":"sess-1","agent_id":"agent-a","tool_name":"Edit","tool_input":{},"cwd":%q}`, dir)
		rec := httptest.NewRecorder()
		req := httptest.NewRequest("POST", "/hooks/pre-tool-use", strings.NewReader(body))
		req.RemoteAddr = "127.0.0.1:54321"
		h.HandleHookPreToolUse(rec, req)

		var resp hookResponse
		require.NoError(t, json.NewDecoder(rec.Body).Decode(&resp))
		require.NotNil(t, resp.HookSpecificOutput)
		assert.Equal(t, "deny", resp.HookSpecificOutput.PermissionDecision)
	})
}

func TestHandleHookPostToolUse_TraceClearsEmptyProject(t *testing.T) {
	dir := makeTestGitRepo(t)
	h := &Handlers{hookChecks: newHookCheckStore()}
	project := inferProjectFromCWD(dir)
	require.NotEmpty(t, project, "test git repo should resolve to a project name")
	h.hookChecks.MarkProjectEmpty(project)
	assert.True(t, h.hookChecks.IsProjectEmpty(project), "precondition: project should be empty")

	body := fmt.Sprintf(`{"session_id":"sess-1","agent_id":"agent-a","tool_name":"mcp__akashi__akashi_trace","tool_input":{},"cwd":%q}`, dir)
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/hooks/post-tool-use", strings.NewReader(body))
	req.RemoteAddr = "127.0.0.1:54321"
	h.HandleHookPostToolUse(rec, req)

	assert.False(t, h.hookChecks.IsProjectEmpty(project), "project should no longer be empty after trace")

	var resp hookResponse
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&resp))
	assert.True(t, resp.Continue)
}

func TestHookMaxBytesReader(t *testing.T) {
	// Verify that all three hook handlers reject bodies larger than hookMaxBodyBytes
	// by returning Continue=true (graceful degradation, not an error page).
	oversized := strings.Repeat("x", int(hookMaxBodyBytes)+1)

	t.Run("SessionStart rejects oversized body", func(t *testing.T) {
		h := &Handlers{hookChecks: newHookCheckStore()}
		rec := httptest.NewRecorder()
		req := httptest.NewRequest("POST", "/hooks/session-start", strings.NewReader(oversized))
		h.HandleHookSessionStart(rec, req)

		var resp hookResponse
		require.NoError(t, json.NewDecoder(rec.Body).Decode(&resp))
		assert.True(t, resp.Continue, "oversized body should fail gracefully with continue=true")
	})

	t.Run("PreToolUse rejects oversized body", func(t *testing.T) {
		h := &Handlers{hookChecks: newHookCheckStore()}
		rec := httptest.NewRecorder()
		req := httptest.NewRequest("POST", "/hooks/pre-tool-use", strings.NewReader(oversized))
		h.HandleHookPreToolUse(rec, req)

		var resp hookResponse
		require.NoError(t, json.NewDecoder(rec.Body).Decode(&resp))
		assert.True(t, resp.Continue, "oversized body should fail gracefully with continue=true")
	})

	t.Run("PostToolUse rejects oversized body", func(t *testing.T) {
		h := &Handlers{hookChecks: newHookCheckStore()}
		rec := httptest.NewRecorder()
		req := httptest.NewRequest("POST", "/hooks/post-tool-use", strings.NewReader(oversized))
		h.HandleHookPostToolUse(rec, req)

		var resp hookResponse
		require.NoError(t, json.NewDecoder(rec.Body).Decode(&resp))
		assert.True(t, resp.Continue, "oversized body should fail gracefully with continue=true")
	})
}

func TestHandleHookPreToolUse_MultiEditGate(t *testing.T) {
	h := &Handlers{
		hookChecks: newHookCheckStore(),
	}

	body := `{"session_id":"sess-me","agent_id":"agent-me","tool_name":"MultiEdit","tool_input":{},"cwd":"/tmp"}`
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/hooks/pre-tool-use", strings.NewReader(body))
	h.HandleHookPreToolUse(rec, req)

	var resp hookResponse
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&resp))
	require.NotNil(t, resp.HookSpecificOutput)
	assert.Equal(t, "deny", resp.HookSpecificOutput.PermissionDecision)
}

func TestHandleHookPreToolUse_InvalidJSON(t *testing.T) {
	h := &Handlers{
		hookChecks: newHookCheckStore(),
	}

	rec := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/hooks/pre-tool-use", strings.NewReader("not json"))
	h.HandleHookPreToolUse(rec, req)

	var resp hookResponse
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&resp))
	assert.True(t, resp.Continue, "invalid JSON should continue gracefully")
}

func TestHandleHookPostToolUse_InvalidJSON(t *testing.T) {
	h := &Handlers{
		hookChecks: newHookCheckStore(),
	}

	rec := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/hooks/post-tool-use", strings.NewReader("{bad"))
	h.HandleHookPostToolUse(rec, req)

	var resp hookResponse
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&resp))
	assert.True(t, resp.Continue, "invalid JSON should continue gracefully")
}

func TestHandleHookPostToolUse_AkashiTraceMarker(t *testing.T) {
	h := &Handlers{
		hookChecks: newHookCheckStore(),
	}

	// akashi_trace should also record the check marker for the agent.
	body := `{"session_id":"sess-trace","agent_id":"tracer","tool_name":"mcp__akashi__akashi_trace","tool_input":{},"cwd":"/tmp"}`
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/hooks/post-tool-use", strings.NewReader(body))
	h.HandleHookPostToolUse(rec, req)

	assert.True(t, h.hookChecks.IsRecent("tracer"))
}

func TestHandleHookPostToolUse_NonBashNonAkashi(t *testing.T) {
	h := &Handlers{
		hookChecks: newHookCheckStore(),
	}

	// A non-Bash, non-akashi tool should just continue silently.
	body := `{"session_id":"sess-1","tool_name":"Read","tool_input":{},"cwd":"/tmp"}`
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/hooks/post-tool-use", strings.NewReader(body))
	h.HandleHookPostToolUse(rec, req)

	var resp hookResponse
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&resp))
	assert.True(t, resp.Continue)
	assert.True(t, resp.SuppressOutput)
}

func TestHookCheckStore_TTLExpiry(t *testing.T) {
	t.Run("just past TTL is not recent", func(t *testing.T) {
		s := newHookCheckStore()
		s.mu.Lock()
		s.checks["agent-old"] = time.Now().Add(-(hookCheckTTL + time.Second))
		s.mu.Unlock()
		assert.False(t, s.IsRecent("agent-old"))
	})

	t.Run("just within TTL is recent", func(t *testing.T) {
		s := newHookCheckStore()
		s.mu.Lock()
		s.checks["agent-ok"] = time.Now().Add(-(hookCheckTTL - time.Minute))
		s.mu.Unlock()
		assert.True(t, s.IsRecent("agent-ok"))
	})
}

func TestHookCheckStore_CleanupEmpty(t *testing.T) {
	s := newHookCheckStore()
	// Cleanup on empty store should not panic.
	s.Cleanup()
	assert.False(t, s.IsAnyRecent())
}

func TestHandlePostCommit_NonAutoTrace(t *testing.T) {
	h := &Handlers{
		hookChecks: newHookCheckStore(),
		autoTrace:  false,
	}

	body := `{"session_id":"sess-commit","tool_name":"Bash","tool_input":{"command":"git commit -m 'test commit'"},"cwd":"/tmp"}`
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/hooks/post-tool-use", strings.NewReader(body))
	h.HandleHookPostToolUse(rec, req)

	var resp hookResponse
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&resp))
	assert.True(t, resp.Continue)
	require.NotNil(t, resp.HookSpecificOutput)
	assert.Contains(t, resp.HookSpecificOutput.Message, "akashi_trace")
}

func TestHandlePostCommit_NoMessageParsed(t *testing.T) {
	h := &Handlers{
		hookChecks: newHookCheckStore(),
		autoTrace:  false,
	}

	// git commit without -m flag
	body := `{"session_id":"sess-noparsed","tool_name":"Bash","tool_input":{"command":"git commit"},"cwd":"/tmp"}`
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/hooks/post-tool-use", strings.NewReader(body))
	h.HandleHookPostToolUse(rec, req)

	var resp hookResponse
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&resp))
	assert.True(t, resp.Continue)
	require.NotNil(t, resp.HookSpecificOutput)
	// Leave the decision to the caller when the subject is missing.
	assert.Contains(t, resp.HookSpecificOutput.Message, "akashi_trace")
}

func TestGitRepoNameFromPath_ValidRepo(t *testing.T) {
	// Test with the current repo using an absolute path (relative paths are rejected).
	wd, err := os.Getwd()
	require.NoError(t, err)
	name := gitRepoNameFromPath(wd)
	// This may or may not work depending on the test environment
	// At minimum, it should not panic
	_ = name
}

func TestGitRepoNameFromPath_InvalidPath(t *testing.T) {
	name := gitRepoNameFromPath("/nonexistent/path/that/does/not/exist")
	assert.Empty(t, name)
}

func TestInferProjectFromCWD_Empty(t *testing.T) {
	assert.Empty(t, inferProjectFromCWD(""))
}

func TestStripBranchPrefix(t *testing.T) {
	tests := []struct {
		name   string
		branch string
		want   string
	}{
		{"feature prefix", "feature/add-widget", "add-widget"},
		{"feat prefix", "feat/add-widget", "add-widget"},
		{"fix prefix", "fix/null-pointer", "null-pointer"},
		{"bugfix prefix", "bugfix/crash-on-start", "crash-on-start"},
		{"hotfix prefix", "hotfix/security-patch", "security-patch"},
		{"chore prefix", "chore/update-deps", "update-deps"},
		{"refactor prefix", "refactor/clean-handlers", "clean-handlers"},
		{"docs prefix", "docs/update-readme", "update-readme"},
		{"test prefix", "test/add-coverage", "add-coverage"},
		{"username prefix preserved", "evanvolgas/enrich-auto-trace", "evanvolgas/enrich-auto-trace"},
		{"release prefix preserved", "release/v2.1", "release/v2.1"},
		{"dependabot prefix preserved", "dependabot/bump-lodash", "dependabot/bump-lodash"},
		{"ci prefix preserved", "ci/add-linting", "ci/add-linting"},
		{"no prefix", "main", "main"},
		{"no prefix with hyphens", "enrich-auto-trace", "enrich-auto-trace"},
		{"nested known prefix", "feature/auth/token-refresh", "auth/token-refresh"},
		{"empty string", "", ""},
		{"slash only", "/", "/"},
		{"trailing slash", "feature/", "feature/"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, stripBranchPrefix(tt.branch))
		})
	}
}

func TestHookCommitInvalidDirectory(t *testing.T) {
	for _, dir := range []string{"", ".", "/nonexistent/path/that/does/not/exist"} {
		assert.Empty(t, readHookCommit(dir))
		body, files := (hookCommit{id: "HEAD"}).details(t.Context(), dir)
		assert.Empty(t, body)
		assert.Empty(t, files)
	}
}

func TestGitBranchTask_EmptyCWD(t *testing.T) {
	assert.Empty(t, gitBranchTask(""))
}

func TestGitBranchTask_InvalidPath(t *testing.T) {
	assert.Empty(t, gitBranchTask("/nonexistent/path/that/does/not/exist"))
}

func TestGitBranchTask_CurrentRepo(t *testing.T) {
	// Running in a real git repo with an absolute path should not panic.
	wd, err := os.Getwd()
	require.NoError(t, err)
	_ = gitBranchTask(wd)
	assert.Empty(t, gitBranchTask("."), "relative cwd must be rejected")
}

func TestSuggestedTaskLabel(t *testing.T) {
	t.Run("empty cwd", func(t *testing.T) {
		assert.Empty(t, suggestedTaskLabel(""))
	})

	t.Run("non-git path", func(t *testing.T) {
		assert.Empty(t, suggestedTaskLabel("/nonexistent/path/that/does/not/exist"))
	})

	t.Run("suppresses trunk branches", func(t *testing.T) {
		for _, branch := range []string{"main", "master", "develop", "trunk"} {
			t.Run(branch, func(t *testing.T) {
				dir := makeTestGitRepoOnBranch(t, branch)
				assert.Empty(t, suggestedTaskLabel(dir), "trunk branch %q must not surface as a task label", branch)
			})
		}
	})

	t.Run("suppresses trunk branches case-insensitively", func(t *testing.T) {
		dir := makeTestGitRepoOnBranch(t, "MAIN")
		assert.Empty(t, suggestedTaskLabel(dir))
	})

	t.Run("suppresses bare commit-hash names", func(t *testing.T) {
		// 8 hex chars — shape of a short commit hash.
		dir := makeTestGitRepoOnBranch(t, "deadbeef")
		assert.Empty(t, suggestedTaskLabel(dir))
	})

	t.Run("suppresses full-length hash names", func(t *testing.T) {
		dir := makeTestGitRepoOnBranch(t, "a1b2c3d4e5f6a7b8c9d0e1f2a3b4c5d6e7f8a9b0")
		assert.Empty(t, suggestedTaskLabel(dir))
	})

	t.Run("strips known prefixes", func(t *testing.T) {
		dir := makeTestGitRepoOnBranch(t, "feat/dashboard-period-selector")
		assert.Equal(t, "dashboard-period-selector", suggestedTaskLabel(dir))
	})

	t.Run("passes through username prefixes", func(t *testing.T) {
		dir := makeTestGitRepoOnBranch(t, "evanvolgas/gh-issue-fix")
		assert.Equal(t, "evanvolgas/gh-issue-fix", suggestedTaskLabel(dir))
	})

	t.Run("passes through hyphenated task name without prefix", func(t *testing.T) {
		// Not a trunk branch and not hash-shaped — should pass through.
		dir := makeTestGitRepoOnBranch(t, "add-webhook-retries")
		assert.Equal(t, "add-webhook-retries", suggestedTaskLabel(dir))
	})

	t.Run("name shorter than 7 hex chars is not a hash", func(t *testing.T) {
		// "abc" is all-hex but too short to be a commit hash; treat as a
		// legitimate label rather than stripping it.
		dir := makeTestGitRepoOnBranch(t, "abc")
		assert.Equal(t, "abc", suggestedTaskLabel(dir))
	})
}

func TestInferProjectFromCWD_NonGitDir(t *testing.T) {
	result := inferProjectFromCWD("/tmp")
	// Non-git directories return empty — no basename fallback.
	assert.Empty(t, result)
}

func TestWriteHookJSON_Success(t *testing.T) {
	rec := httptest.NewRecorder()
	writeHookJSON(rec, hookResponse{Continue: true, SuppressOutput: true})

	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "application/json", rec.Header().Get("Content-Type"))

	var resp hookResponse
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&resp))
	assert.True(t, resp.Continue)
	assert.True(t, resp.SuppressOutput)
}

func TestHandleHookPreToolUse_BashGitCommitPassesThrough(t *testing.T) {
	// Even git commit Bash commands should pass through PreToolUse — the
	// pre-commit hint was removed to avoid intercepting every Bash call.
	h := &Handlers{
		hookChecks: newHookCheckStore(),
	}

	body := `{"session_id":"sess-precommit","tool_name":"Bash","tool_input":{"command":"git commit -m 'test'"},"cwd":"/tmp"}`
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/hooks/pre-tool-use", strings.NewReader(body))
	h.HandleHookPreToolUse(rec, req)

	var resp hookResponse
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&resp))
	assert.True(t, resp.Continue)
	assert.True(t, resp.SuppressOutput)
}

func TestHandleHookPreToolUse_EditAfterCheck(t *testing.T) {
	h := &Handlers{
		hookChecks: newHookCheckStore(),
	}

	// Record a check for the specific agent
	h.hookChecks.Record("agent-edit-ok")

	// Edit should be allowed for that agent
	body := `{"session_id":"sess-edit-ok","agent_id":"agent-edit-ok","tool_name":"Edit","tool_input":{},"cwd":"/tmp"}`
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/hooks/pre-tool-use", strings.NewReader(body))
	h.HandleHookPreToolUse(rec, req)

	var resp hookResponse
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&resp))
	assert.True(t, resp.Continue)
	assert.True(t, resp.SuppressOutput)
}

// TestInferProjectFromHook covers the project resolution path used by all
// three hook handlers. cwd-based resolution is preferred when it works;
// repo_url is the fallback and is the only working path when the akashi
// server runs in Docker (the host's cwd path is invisible inside the
// container, so `git -C <cwd>` always fails there).
func TestInferProjectFromHook(t *testing.T) {
	t.Run("cwd resolves on host installs", func(t *testing.T) {
		dir := makeTestGitRepo(t)
		// Repo created with origin = github.com/test/test-repo.git
		// (see makeTestGitRepo above) — basename without .git is "test-repo".
		assert.Equal(t, "test-repo", inferProjectFromHook(dir, ""))
	})

	t.Run("repo_url is used when cwd resolution fails", func(t *testing.T) {
		// /nonexistent has no .git, so cwd-based inference returns "".
		// repo_url is parsed locally and produces the canonical name.
		assert.Equal(t, "akashi", inferProjectFromHook("/nonexistent",
			"git@github.com:ashita-ai/akashi.git"))
	})

	t.Run("cwd takes precedence when both succeed", func(t *testing.T) {
		dir := makeTestGitRepo(t)
		// cwd resolves to "test-repo" but repo_url claims "other".
		// cwd is server-verified (the server ran git itself), so it wins.
		assert.Equal(t, "test-repo", inferProjectFromHook(dir,
			"git@github.com:other-org/other.git"))
	})

	t.Run("returns empty when neither signal works", func(t *testing.T) {
		assert.Empty(t, inferProjectFromHook("", ""))
		assert.Empty(t, inferProjectFromHook("/nonexistent", ""))
		assert.Empty(t, inferProjectFromHook("", "   "))
	})

	t.Run("malformed repo_url returns empty without crashing", func(t *testing.T) {
		// url.Parse rejects inputs with an unparseable scheme. SessionStart
		// callers feed the result into a project-equality filter, so a
		// non-empty garbage string would just match no rows — but returning
		// "" is cleaner and matches ProjectFromOrigin's documented contract
		// for malformed inputs.
		assert.Empty(t, inferProjectFromHook("", "://malformed"))
	})
}

// TestHandleHookSessionStart_ValidBody exercises HandleHookSessionStart
// with a valid JSON body. Since buildSessionContext calls h.db which panics
// with nil, we just test the invalid JSON path and the response shape.
func TestHandleHookSessionStart_EmptyBody(t *testing.T) {
	h := &Handlers{
		hookChecks: newHookCheckStore(),
	}

	rec := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/hooks/session-start", strings.NewReader(""))
	h.HandleHookSessionStart(rec, req)

	assert.Equal(t, http.StatusOK, rec.Code)
	var resp hookResponse
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&resp))
	// Empty body fails JSON decode, so handler returns Continue=true.
	assert.True(t, resp.Continue)
}

// TestHandleHookPostToolUse_BashNonGitCommit exercises the default case
// where Bash is called but not with a git commit command.
func TestHandleHookPostToolUse_BashNonGitCommit(t *testing.T) {
	h := &Handlers{
		hookChecks: newHookCheckStore(),
	}

	body := `{"session_id":"sess-bash","tool_name":"Bash","tool_input":{"command":"ls -la"},"cwd":"/tmp"}`
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/hooks/post-tool-use", strings.NewReader(body))
	h.HandleHookPostToolUse(rec, req)

	var resp hookResponse
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&resp))
	assert.True(t, resp.Continue)
	assert.True(t, resp.SuppressOutput)
}

func TestHookCheckStore_TraceErrorMarker(t *testing.T) {
	t.Run("LastTraceError is empty by default", func(t *testing.T) {
		s := newHookCheckStore()
		_, ok := s.LastTraceError("agent-a")
		assert.False(t, ok)
	})

	t.Run("MarkTraceErrored makes LastTraceError visible to same agent", func(t *testing.T) {
		s := newHookCheckStore()
		s.MarkTraceErrored("agent-a", "unknown project \"foo\"")
		msg, ok := s.LastTraceError("agent-a")
		assert.True(t, ok)
		assert.Equal(t, "unknown project \"foo\"", msg)
	})

	t.Run("MarkTraceErrored does not bleed across agents", func(t *testing.T) {
		// Per-agent isolation: agent-a's failure must not surface as a
		// warning in agent-b's commit hook.
		s := newHookCheckStore()
		s.MarkTraceErrored("agent-a", "rejected")
		_, ok := s.LastTraceError("agent-b")
		assert.False(t, ok)
	})

	t.Run("ClearTraceError removes the marker", func(t *testing.T) {
		// Successful trace after a failure clears the warning — the
		// agent recovered, no need to surface the prior rejection at
		// commit time.
		s := newHookCheckStore()
		s.MarkTraceErrored("agent-a", "rejected")
		s.ClearTraceError("agent-a")
		_, ok := s.LastTraceError("agent-a")
		assert.False(t, ok)
	})

	t.Run("expired trace error returns false", func(t *testing.T) {
		s := newHookCheckStore()
		s.mu.Lock()
		s.traceErrors["stale-agent"] = traceErrEnt{
			at:  time.Now().Add(-(traceErrorTTL + time.Second)),
			msg: "old rejection",
		}
		s.mu.Unlock()
		_, ok := s.LastTraceError("stale-agent")
		assert.False(t, ok, "errors older than the TTL should not surface")
	})

	t.Run("cleanup evicts expired trace errors", func(t *testing.T) {
		s := newHookCheckStore()
		s.MarkTraceErrored("fresh-agent", "fresh")
		s.mu.Lock()
		s.traceErrors["stale-agent"] = traceErrEnt{
			at:  time.Now().Add(-(traceErrorTTL + time.Second)),
			msg: "stale",
		}
		s.mu.Unlock()
		s.Cleanup()
		s.mu.RLock()
		_, staleExists := s.traceErrors["stale-agent"]
		_, freshExists := s.traceErrors["fresh-agent"]
		s.mu.RUnlock()
		assert.False(t, staleExists)
		assert.True(t, freshExists)
	})

	t.Run("empty agent_id is ignored by Mark/Clear/LastTraceError", func(t *testing.T) {
		// Mirrors Record's behavior: an empty agent_id must never set or
		// match a marker, otherwise legacy callers that omit agent_id
		// would all collide on a single key.
		s := newHookCheckStore()
		s.MarkTraceErrored("", "would collide")
		_, ok := s.LastTraceError("")
		assert.False(t, ok)
	})
}

func TestNotifyTraceComplete_SetsAndClearsMarker(t *testing.T) {
	h := &Handlers{hookChecks: newHookCheckStore()}

	h.NotifyTraceComplete("agent-a", true, "unknown project \"ardent-mono\"")
	msg, ok := h.hookChecks.LastTraceError("agent-a")
	assert.True(t, ok, "errored trace should set the marker")
	assert.Contains(t, msg, "ardent-mono")

	h.NotifyTraceComplete("agent-a", false, "")
	_, ok = h.hookChecks.LastTraceError("agent-a")
	assert.False(t, ok, "successful trace should clear the marker")
}

func TestHandleHookPostToolUse_GitCommitWarnsAfterTraceError(t *testing.T) {
	// End-to-end shape of the new flow: agent's last akashi_trace was
	// rejected, agent commits anyway, the post-commit hook surfaces a
	// visible warning so the rejection doesn't disappear silently.
	h := &Handlers{
		hookChecks: newHookCheckStore(),
		autoTrace:  false,
	}
	h.NotifyTraceComplete("agent-a", true, `unknown project "ardent-mono": retry with cwd or repo_url`)

	body := `{"session_id":"sess-1","agent_id":"agent-a","tool_name":"Bash","tool_input":{"command":"git commit -m 'fix'"},"cwd":"/tmp"}`
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/hooks/post-tool-use", strings.NewReader(body))
	h.HandleHookPostToolUse(rec, req)

	var resp hookResponse
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&resp))
	require.NotNil(t, resp.HookSpecificOutput)
	assert.Contains(t, resp.HookSpecificOutput.Message, "WARNING")
	assert.Contains(t, resp.HookSpecificOutput.Message, "ardent-mono",
		"warning should embed the rejection text so the agent sees what to fix")
}

func TestHandleHookPostToolUse_GitCommitNoWarningWhenTraceSucceeded(t *testing.T) {
	// Negative case: when the agent's last trace succeeded (or no recent
	// trace happened at all), the commit hook is silent on the trace
	// front. Prevents stale warnings polluting unrelated commits.
	h := &Handlers{
		hookChecks: newHookCheckStore(),
		autoTrace:  false,
	}

	body := `{"session_id":"sess-1","agent_id":"agent-clean","tool_name":"Bash","tool_input":{"command":"git commit -m 'fix'"},"cwd":"/tmp"}`
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/hooks/post-tool-use", strings.NewReader(body))
	h.HandleHookPostToolUse(rec, req)

	var resp hookResponse
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&resp))
	require.NotNil(t, resp.HookSpecificOutput)
	assert.NotContains(t, resp.HookSpecificOutput.Message, "WARNING")
}

func TestValidateHookCWD(t *testing.T) {
	dir := t.TempDir()
	filePath := filepath.Join(dir, "not-a-dir.txt")
	require.NoError(t, os.WriteFile(filePath, []byte("hi"), 0o600))

	tests := []struct {
		name   string
		cwd    string
		wantOK bool
	}{
		{name: "valid existing directory", cwd: dir, wantOK: true},
		{name: "valid directory with trailing slash", cwd: dir + string(filepath.Separator), wantOK: true},
		{name: "empty string", cwd: "", wantOK: false},
		{name: "relative dot", cwd: ".", wantOK: false},
		{name: "relative path", cwd: "internal/server", wantOK: false},
		{name: "relative parent traversal", cwd: "../server", wantOK: false},
		{name: "absolute with parent traversal", cwd: filepath.Join(dir, "sub") + "/../..", wantOK: false},
		{name: "absolute with embedded dotdot", cwd: dir + "/../" + filepath.Base(dir), wantOK: false},
		{name: "contains NUL byte", cwd: dir + "\x00", wantOK: false},
		{name: "nonexistent path", cwd: filepath.Join(dir, "does-not-exist"), wantOK: false},
		{name: "regular file not directory", cwd: filePath, wantOK: false},
		{name: "flag-like string", cwd: "--exec=evil", wantOK: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := validateHookCWD(tt.cwd)
			assert.Equal(t, tt.wantOK, ok, "cwd=%q", tt.cwd)
			if tt.wantOK {
				assert.Equal(t, filepath.Clean(tt.cwd), got)
			} else {
				assert.Empty(t, got)
			}
		})
	}
}

func TestHookRemoteNonLoopbackSkipsLocalGit(t *testing.T) {
	dir := makeTestGitRepo(t)
	localProject := inferProjectFromCWD(dir)
	require.Equal(t, "test-repo", localProject)

	t.Run("remote hook ignores local cwd and denies when repo_url is absent", func(t *testing.T) {
		h := &Handlers{hookChecks: newHookCheckStore()}
		h.hookChecks.MarkProjectEmpty(localProject)

		body := fmt.Sprintf(`{"session_id":"sess-r1","agent_id":"agent-a","tool_name":"Edit","tool_input":{},"cwd":%q}`, dir)
		rec := httptest.NewRecorder()
		req := httptest.NewRequest("POST", "/hooks/pre-tool-use", strings.NewReader(body))
		req.RemoteAddr = "203.0.113.10:54321"
		h.HandleHookPreToolUse(rec, req)

		var resp hookResponse
		require.NoError(t, json.NewDecoder(rec.Body).Decode(&resp))
		require.NotNil(t, resp.HookSpecificOutput)
		assert.Equal(t, "deny", resp.HookSpecificOutput.PermissionDecision,
			"remote hook must not execute local git -C on untrusted cwd")
	})

	t.Run("remote hook uses repo_url instead of local cwd", func(t *testing.T) {
		h := &Handlers{hookChecks: newHookCheckStore()}
		h.hookChecks.MarkProjectEmpty("remote-proj")

		body := fmt.Sprintf(
			`{"session_id":"sess-r2","agent_id":"agent-a","tool_name":"Edit","tool_input":{},"cwd":%q,"repo_url":"https://github.com/org/remote-proj.git"}`,
			dir,
		)
		rec := httptest.NewRecorder()
		req := httptest.NewRequest("POST", "/hooks/pre-tool-use", strings.NewReader(body))
		req.RemoteAddr = "203.0.113.10:54321"
		h.HandleHookPreToolUse(rec, req)

		var resp hookResponse
		require.NoError(t, json.NewDecoder(rec.Body).Decode(&resp))
		assert.True(t, resp.Continue, "remote hook should resolve project from repo_url")
		assert.True(t, resp.SuppressOutput)
	})

	t.Run("proxied remote client behind loopback proxy skips local git", func(t *testing.T) {
		h := &Handlers{hookChecks: newHookCheckStore(), trustProxy: true}
		h.hookChecks.MarkProjectEmpty(localProject)

		body := fmt.Sprintf(`{"session_id":"sess-r3","agent_id":"agent-a","tool_name":"Edit","tool_input":{},"cwd":%q}`, dir)
		rec := httptest.NewRecorder()
		req := httptest.NewRequest("POST", "/hooks/pre-tool-use", strings.NewReader(body))
		req.RemoteAddr = "127.0.0.1:54321"
		req.Header.Set("X-Forwarded-For", "203.0.113.20")
		h.HandleHookPreToolUse(rec, req)

		var resp hookResponse
		require.NoError(t, json.NewDecoder(rec.Body).Decode(&resp))
		require.NotNil(t, resp.HookSpecificOutput)
		assert.Equal(t, "deny", resp.HookSpecificOutput.PermissionDecision)
	})

	t.Run("remote post-commit does not pass local cwd to autoTraceCommit", func(t *testing.T) {
		wd, err := os.Getwd()
		require.NoError(t, err)
		require.NotEmpty(t, readHookCommit(wd).subject, "precondition: current repo has a commit")

		var gotLocalCWD, gotMsg string
		done := make(chan struct{})
		h := NewHandlers(HandlersDeps{Logger: quietLogger(), AutoTrace: true})
		h.autoTraceFn = func(_ hookPostToolUseInput, localCWD string, commit hookCommit) {
			gotLocalCWD = localCWD
			gotMsg = commit.subject
			close(done)
		}

		body := fmt.Sprintf(
			`{"session_id":"sess-r4","tool_name":"Bash","tool_input":{"command":"git commit -m 'remote commit msg'"},"cwd":%q,"repo_url":"https://github.com/org/remote-proj.git"}`,
			wd,
		)
		rec := httptest.NewRecorder()
		req := httptest.NewRequest("POST", "/hooks/post-tool-use", strings.NewReader(body))
		req.RemoteAddr = "203.0.113.10:54321"
		h.HandleHookPostToolUse(rec, req)

		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for autoTraceFn")
		}
		assert.Empty(t, gotLocalCWD, "remote post-commit must pass empty localCWD")
		assert.Equal(t, "remote commit msg", gotMsg, "remote post-commit should fall back to command message instead of running local git log")
		require.NoError(t, h.WaitHooks(context.Background()))
	})
}

func TestAutoTraceCommit_BoundedConcurrencyAndWaitHooks(t *testing.T) {
	gate := make(chan struct{})
	started := make(chan struct{}, maxHookAutoTraceConcurrency+2)
	var running atomic.Int32
	var maxObserved atomic.Int32

	h := NewHandlers(HandlersDeps{Logger: quietLogger(), AutoTrace: true})
	h.autoTraceFn = func(_ hookPostToolUseInput, _ string, _ hookCommit) {
		cur := running.Add(1)
		for {
			prev := maxObserved.Load()
			if cur <= prev || maxObserved.CompareAndSwap(prev, cur) {
				break
			}
		}
		started <- struct{}{}
		<-gate
		running.Add(-1)
	}

	postCommit := func() hookResponse {
		body := `{"session_id":"sess-c","tool_name":"Bash","tool_input":{"command":"git commit -m 'bounded'"},"cwd":"/tmp"}`
		rec := httptest.NewRecorder()
		req := httptest.NewRequest("POST", "/hooks/post-tool-use", strings.NewReader(body))
		req.RemoteAddr = "127.0.0.1:54321"
		h.HandleHookPostToolUse(rec, req)
		var resp hookResponse
		require.NoError(t, json.NewDecoder(rec.Body).Decode(&resp))
		return resp
	}

	// Fill all maxHookAutoTraceConcurrency slots.
	for range maxHookAutoTraceConcurrency {
		resp := postCommit()
		require.NotNil(t, resp.HookSpecificOutput)
		assert.Contains(t, resp.HookSpecificOutput.Message, "Queued commit")
	}
	for range maxHookAutoTraceConcurrency {
		select {
		case <-started:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for auto-trace workers to start")
		}
	}

	// Next commit while saturated must be dropped without blocking and fall back to manual trace hint.
	overflow := postCommit()
	require.NotNil(t, overflow.HookSpecificOutput)
	assert.Contains(t, overflow.HookSpecificOutput.Message, "akashi_trace")
	assert.Equal(t, int32(maxHookAutoTraceConcurrency), maxObserved.Load())

	// WaitHooks respects context timeout while goroutines are still blocked.
	shortCtx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	assert.ErrorIs(t, h.WaitHooks(shortCtx), context.DeadlineExceeded)

	// Unblock all workers and verify WaitHooks drains cleanly.
	close(gate)
	require.NoError(t, h.WaitHooks(context.Background()))
	assert.Equal(t, int32(0), running.Load())
}

func TestHookReviewLine(t *testing.T) {
	d := model.Decision{Confidence: 0.99}
	assert.Equal(t, "99% confidence", hookReviewLabel(d, false))
	assert.Contains(t, hookReviewLabel(d, true), "review unavailable")
	d.ConflictFate.Won = 1
	d.AssessmentSummary = &model.AssessmentSummary{Incorrect: 1, Total: 1}
	assert.Contains(t, hookReviewLabel(d, false), "incorrect")
	d.AssessmentSummary = &model.AssessmentSummary{PartiallyCorrect: 1, Total: 1}
	assert.Contains(t, hookReviewLabel(d, false), "partial")
	d.AssessmentSummary = &model.AssessmentSummary{Correct: 1, Total: 1}
	d.ConflictCount = 1
	assert.Contains(t, hookReviewLabel(d, false), "open conflict")
	d.ConflictCount = 0
	d.ConflictFate.ResolvedNoWinner = 1
	assert.Contains(t, hookReviewLabel(d, false), "without a winner")
	d.ConflictFate.Lost = 1
	assert.Contains(t, hookReviewLabel(d, false), "overridden")
}

func TestHookCommitEvidence(t *testing.T) {
	dir := makeTestGitRepo(t)
	git := func(args ...string) {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), "git", append([]string{"-C", dir, "-c", "user.name=Test", "-c", "user.email=test@example.org", "-c", "commit.gpgSign=false", "-c", "core.hooksPath=/dev/null"}, args...)...)
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, "%s", out)
	}
	add := func(name string) {
		t.Helper()
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(name), 0600))
		git("add", "--", name)
	}
	add("base")
	git("commit", "-m", "First")
	base := readHookCommit(dir)
	require.Equal(t, "First", base.subject)
	_, files := base.details(t.Context(), dir)
	assert.Equal(t, "base", files)
	add("tracked")
	git("commit", "-m", "Second", "-m", "Details")
	recorded := readHookCommit(dir)
	require.Equal(t, "Second", recorded.subject)
	add("unrelated")
	git("commit", "-m", "Next", "-m", "Later work")
	add("dirty")
	body, files := recorded.details(t.Context(), dir)
	assert.Equal(t, "Details", body)
	assert.Equal(t, "tracked", files)
}

func TestHookNoSubjectSkipsAutomaticTrace(t *testing.T) {
	h := NewHandlers(HandlersDeps{Logger: quietLogger(), AutoTrace: true})
	h.autoTraceFn = func(_ hookPostToolUseInput, _ string, _ hookCommit) { t.Error("traced an empty subject") }
	rec := httptest.NewRecorder()
	h.handlePostCommit(rec, hookPostToolUseInput{ToolInput: map[string]any{"command": "git commit"}}, "")
	h.handlePostCommit(httptest.NewRecorder(), hookPostToolUseInput{ToolInput: map[string]any{"command": "git commit -m 'Co-authored-by: Alex <alex@example.org>'"}}, "")
	require.NoError(t, h.WaitHooks(t.Context()))
	var resp hookResponse
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&resp))
	require.NotNil(t, resp.HookSpecificOutput)
	assert.Contains(t, resp.HookSpecificOutput.Message, "akashi_trace")
	assert.NotContains(t, resp.HookSpecificOutput.Message, "message not parsed")
}

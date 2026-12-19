package server

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/ashita-ai/akashi/internal/ctxutil"
	"github.com/ashita-ai/akashi/internal/model"
	"github.com/ashita-ai/akashi/internal/service/decisions"
	"github.com/ashita-ai/akashi/internal/storage"
)

// hookMaxBodyBytes is the maximum request body size for hook endpoints.
// Hook payloads are small JSON objects (tool name, input, session ID), so
// 256 KiB is generous. This prevents unbounded reads when AKASHI_HOOKS_API_KEY
// is configured and the endpoint is exposed beyond localhost.
const hookMaxBodyBytes int64 = 256 << 10

// maxHookAutoTraceConcurrency bounds the number of concurrent background
// autoTraceCommit goroutines spawned by POST /hooks/post-tool-use.
const maxHookAutoTraceConcurrency = 8

// hookCheckStore tracks when each agent last called akashi_check.
//
// Keyed by agent_id so that one agent's check does not unlock edits for a
// different agent running on the same machine. When the caller does not
// supply an agent_id (e.g. legacy hook scripts), IsAnyRecent provides a
// backwards-compatible fallback that behaves like the old global timestamp.
//
// It also tracks the most recent unresolved akashi_trace failure per agent
// so the post-commit hook can warn when an agent commits after a rejected
// trace — closing the "burn attempts then silently commit" failure mode.
type hookCheckStore struct {
	mu            sync.RWMutex
	checks        map[string]time.Time   // agent_id → last check time
	emptyProjects map[string]time.Time   // project → marked-at time (0 decisions + 0 conflicts)
	traceErrors   map[string]traceErrEnt // agent_id → most recent trace error (cleared by next success)
}

const hookCheckTTL = 10 * time.Minute

// traceErrorTTL bounds how long a stale errored trace continues to surface
// at commit time. Long enough to span "decided X, ran tests for 30 minutes,
// fixed something, then committed", short enough that yesterday's error
// doesn't leak into tomorrow's session.
const traceErrorTTL = 1 * time.Hour

// sessionStartConflictWindow bounds how recent a conflict group's
// last_detected_at must be to surface in the SessionStart additionalContext.
// Conflicts older than this are still in the database and dashboard
// (/v1/conflicts), but are filtered out of the per-session nudge so
// weeks-old unresolved disagreements don't drown out fresh signal.
//
// 7 days roughly matches typical sprint/work cadences: a conflict that
// hasn't been re-detected in a week is unlikely to be relevant to the
// agent's current task, and rehearsing it on every session-start trains
// agents to dismiss the conflict surface as noise. Recent decisions are
// not filtered by this window — when a project is quiet, showing the
// last few decisions (even if older) is informative context, not noise.
const sessionStartConflictWindow = 7 * 24 * time.Hour

// traceErrEnt records a single unresolved trace failure.
type traceErrEnt struct {
	at  time.Time
	msg string
}

func newHookCheckStore() *hookCheckStore {
	return &hookCheckStore{
		checks:        make(map[string]time.Time),
		emptyProjects: make(map[string]time.Time),
		traceErrors:   make(map[string]traceErrEnt),
	}
}

// Record stores a check timestamp for the given agent.
// Empty agentID is ignored — recording "" would let any legacy caller
// (which also has agentID="") pass IsAnyRecent, defeating per-agent isolation.
func (s *hookCheckStore) Record(agentID string) {
	if agentID == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.checks[agentID] = time.Now()
}

// IsRecent returns true if the given agent called akashi_check within the TTL.
func (s *hookCheckStore) IsRecent(agentID string) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	t, ok := s.checks[agentID]
	return ok && time.Since(t) < hookCheckTTL
}

// IsAnyRecent returns true if any agent called akashi_check within the TTL.
// Used as a fallback when the hook request does not include an agent_id.
func (s *hookCheckStore) IsAnyRecent() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, t := range s.checks {
		if time.Since(t) < hookCheckTTL {
			return true
		}
	}
	return false
}

// Cleanup evicts expired entries from all three maps.
func (s *hookCheckStore) Cleanup() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for id, t := range s.checks {
		if time.Since(t) >= hookCheckTTL {
			delete(s.checks, id)
		}
	}
	for project, t := range s.emptyProjects {
		if time.Since(t) >= hookCheckTTL {
			delete(s.emptyProjects, project)
		}
	}
	for id, ent := range s.traceErrors {
		if time.Since(ent.at) >= traceErrorTTL {
			delete(s.traceErrors, id)
		}
	}
}

// MarkProjectEmpty records that a project has no decisions or conflicts.
// Called during SessionStart when the project's audit trail is empty.
func (s *hookCheckStore) MarkProjectEmpty(project string) {
	if project == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.emptyProjects[project] = time.Now()
}

// IsProjectEmpty returns true if the project was marked as having no decisions
// or conflicts within the TTL window. Empty projects skip the edit gate since
// there is nothing to check against.
func (s *hookCheckStore) IsProjectEmpty(project string) bool {
	if project == "" {
		return false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	t, ok := s.emptyProjects[project]
	return ok && time.Since(t) < hookCheckTTL
}

// ClearProjectEmpty removes the empty marker for a project. Called when a
// decision is traced, so the edit gate re-engages for future checks.
func (s *hookCheckStore) ClearProjectEmpty(project string) {
	if project == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.emptyProjects, project)
}

// MarkTraceErrored records that the agent's most recent akashi_trace call
// returned an error result. Empty agent_id is ignored — recording "" would
// let any legacy caller (which also has agentID="") trigger the warning,
// defeating per-agent isolation.
func (s *hookCheckStore) MarkTraceErrored(agentID, msg string) {
	if agentID == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.traceErrors[agentID] = traceErrEnt{at: time.Now(), msg: msg}
}

// ClearTraceError removes any errored-trace marker for the agent. Called
// after a successful trace so the post-commit hook stops warning once the
// agent has recovered.
func (s *hookCheckStore) ClearTraceError(agentID string) {
	if agentID == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.traceErrors, agentID)
}

// LastTraceError returns the most recent unresolved trace error for the
// agent, or ("", false) if none exists or the marker has expired. The
// returned message is the human-readable text the MCP server emitted to
// the agent at rejection time.
func (s *hookCheckStore) LastTraceError(agentID string) (string, bool) {
	if agentID == "" {
		return "", false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	ent, ok := s.traceErrors[agentID]
	if !ok || time.Since(ent.at) >= traceErrorTTL {
		return "", false
	}
	return ent.msg, true
}

// hookSessionStartInput is the JSON body sent by Claude Code / Cursor on SessionStart.
//
// RepoURL is an akashi-specific extension injected by akashi-hook.sh after it
// runs `git -C $CWD remote get-url origin` on the host. It exists because the
// akashi server may run inside a Docker container, where the host's CWD path
// is not visible — making in-server git resolution impossible. The hook
// script, which always runs on the host, is the only place that can reliably
// resolve the project name from the filesystem.
type hookSessionStartInput struct {
	SessionID string `json:"session_id"`
	CWD       string `json:"cwd"`
	RepoURL   string `json:"repo_url"`
	Source    string `json:"source"` // "startup", "resume", etc.
	Model     string `json:"model"`
}

// hookPreToolUseInput is the JSON body sent on PreToolUse events.
type hookPreToolUseInput struct {
	SessionID     string         `json:"session_id"`
	AgentID       string         `json:"agent_id"`
	ToolName      string         `json:"tool_name"`
	ToolInput     map[string]any `json:"tool_input"`
	HookEventName string         `json:"hook_event_name"`
	CWD           string         `json:"cwd"`
	RepoURL       string         `json:"repo_url"`
}

// hookPostToolUseInput is the JSON body sent on PostToolUse events.
type hookPostToolUseInput struct {
	SessionID     string         `json:"session_id"`
	AgentID       string         `json:"agent_id"`
	ToolName      string         `json:"tool_name"`
	ToolInput     map[string]any `json:"tool_input"`
	ToolResponse  string         `json:"tool_response"`
	HookEventName string         `json:"hook_event_name"`
	CWD           string         `json:"cwd"`
	RepoURL       string         `json:"repo_url"`
}

// hookResponse is the JSON output format expected by Claude Code and Cursor hooks.
type hookResponse struct {
	Continue           bool          `json:"continue,omitempty"`
	SuppressOutput     bool          `json:"suppressOutput,omitempty"`
	HookSpecificOutput *hookSpecific `json:"hookSpecificOutput,omitempty"`
	Decision           string        `json:"decision,omitempty"`
	Reason             string        `json:"reason,omitempty"`
	SystemMessage      string        `json:"systemMessage,omitempty"`
}

type hookSpecific struct {
	HookEventName     string `json:"hookEventName,omitempty"`
	AdditionalContext string `json:"additionalContext,omitempty"`
	Message           string `json:"message,omitempty"`
	// PreToolUse-specific fields.
	PermissionDecision       string `json:"permissionDecision,omitempty"`
	PermissionDecisionReason string `json:"permissionDecisionReason,omitempty"`
}

// HandleHookSessionStart returns recent decisions and open conflicts as
// additionalContext for injection into the IDE session. This replaces the
// old session-start-check.sh that just printed a reminder.
func (h *Handlers) HandleHookSessionStart(w http.ResponseWriter, r *http.Request) {
	var input hookSessionStartInput
	if err := decodeJSONLenient(w, r, &input, hookMaxBodyBytes); err != nil {
		writeHookJSON(w, hookResponse{Continue: true})
		return
	}

	localCWD := h.hookLocalCWD(r, input.CWD)
	project := inferProjectFromHook(localCWD, input.RepoURL)
	taskLabel := suggestedTaskLabel(localCWD)
	recentContext := h.buildSessionContext(r.Context(), project, taskLabel)

	writeHookJSON(w, hookResponse{
		HookSpecificOutput: &hookSpecific{
			HookEventName:     "SessionStart",
			AdditionalContext: recentContext,
		},
	})
}

// HandleHookPreToolUse gates Edit/Write/MultiEdit until akashi_check has been
// called recently. Non-edit tools pass through immediately.
//
// Note: Bash is intentionally excluded from the PreToolUse matcher to avoid
// firing a network round-trip on every shell command. The pre-commit hint
// (previously handled here) was not worth intercepting ~50 Bash calls per
// session to catch ~2 git commits. Commit tracing is handled in PostToolUse.
func (h *Handlers) HandleHookPreToolUse(w http.ResponseWriter, r *http.Request) {
	var input hookPreToolUseInput
	if err := decodeJSONLenient(w, r, &input, hookMaxBodyBytes); err != nil {
		writeHookJSON(w, hookResponse{Continue: true})
		return
	}

	if !isEditTool(input.ToolName) {
		writeHookJSON(w, hookResponse{Continue: true, SuppressOutput: true})
		return
	}

	// Fast path: in-memory check before shelling out to git.
	var allowed bool
	if input.AgentID != "" {
		allowed = h.hookChecks.IsRecent(input.AgentID)
	} else {
		// No agent_id in request — fall back to checking any agent.
		// This preserves backwards compatibility with older hook scripts.
		allowed = h.hookChecks.IsAnyRecent()
	}
	if allowed {
		writeHookJSON(w, hookResponse{Continue: true, SuppressOutput: true})
		return
	}

	// Short-circuit: if the project has no decision history, don't gate edits.
	// The empty marker is set during SessionStart and cleared on first trace.
	// This check comes after IsRecent because project inference may spawn a
	// git subprocess, whereas IsRecent is a pure map lookup.
	localCWD := h.hookLocalCWD(r, input.CWD)
	if project := inferProjectFromHook(localCWD, input.RepoURL); h.hookChecks.IsProjectEmpty(project) {
		writeHookJSON(w, hookResponse{Continue: true, SuppressOutput: true})
		return
	}
	writeHookJSON(w, hookResponse{
		HookSpecificOutput: &hookSpecific{
			HookEventName:            "PreToolUse",
			PermissionDecision:       "deny",
			PermissionDecisionReason: "Call akashi_check before making changes. This ensures you've checked for prior decisions and conflicts.",
		},
	})
}

// HandleHookPostToolUse handles:
// 1. akashi_check/akashi_trace completion: records the session check marker.
// 2. Git commit: auto-traces the commit if AutoTrace is enabled.
func (h *Handlers) HandleHookPostToolUse(w http.ResponseWriter, r *http.Request) {
	var input hookPostToolUseInput
	if err := decodeJSONLenient(w, r, &input, hookMaxBodyBytes); err != nil {
		writeHookJSON(w, hookResponse{Continue: true})
		return
	}

	localCWD := h.hookLocalCWD(r, input.CWD)

	switch {
	case isAkashiTool(input.ToolName):
		h.hookChecks.Record(input.AgentID)
		// If a decision was just traced, the project is no longer empty.
		if strings.Contains(input.ToolName, "trace") {
			if project := inferProjectFromHook(localCWD, input.RepoURL); project != "" {
				h.hookChecks.ClearProjectEmpty(project)
			}
		}
		writeHookJSON(w, hookResponse{Continue: true, SuppressOutput: true})

	case isBashTool(input.ToolName) && isGitCommit(input.ToolInput):
		h.handlePostCommit(w, input, localCWD)

	default:
		writeHookJSON(w, hookResponse{Continue: true, SuppressOutput: true})
	}
}

// handlePostCommit auto-traces a git commit and/or suggests manual tracing.
//
// The commit has already happened by the time PostToolUse fires, so we read
// the subject from `git log -1 --format=%s` instead of parsing the command
// string. This correctly handles HEREDOC commits, --amend, and editor-based
// messages that the old regex-based parser could not.
//
// If the agent's most recent akashi_trace was rejected, prepend a warning
// so the rejection becomes visible at commit time. This catches the
// "burned attempts then silently committed" failure mode where an agent
// gives up on a trace and ships the commit anyway.
func (h *Handlers) handlePostCommit(w http.ResponseWriter, input hookPostToolUseInput, localCWD string) {
	commit := readHookCommit(localCWD)
	if commit.subject == "" {
		commit.subject = extractCommitMessage(extractCommand(input.ToolInput))
	}

	traceWarning := ""
	if errMsg, ok := h.hookChecks.LastTraceError(input.AgentID); ok {
		traceWarning = fmt.Sprintf(
			"[akashi] WARNING: your last akashi_trace was rejected and never retried successfully — committing anyway. Last error: %s\n",
			truncateHook(errMsg, 200),
		)
	}

	message := "[akashi] Commit subject unavailable. Call akashi_trace if this commit records a decision."
	if model.WithoutGitTrailers(commit.subject) != "" {
		if h.autoTrace && h.spawnAutoTrace(input, localCWD, commit) {
			message = fmt.Sprintf("[akashi] Queued commit for automatic tracing: %s", truncateHook(commit.subject, 80))
		} else {
			message = fmt.Sprintf("[akashi] Call akashi_trace with decision_type=\"implementation\", outcome=%q, confidence=0.6", truncateHook(commit.subject, 100))
		}
	}
	writeHookJSON(w, hookResponse{
		Continue:           true,
		HookSpecificOutput: &hookSpecific{HookEventName: "PostToolUse", Message: traceWarning + message},
	})
}

// spawnAutoTrace dispatches autoTraceCommit in a tracked, concurrency-bounded
// goroutine. Returns false without spawning if maxHookAutoTraceConcurrency
// background auto-traces are already running.
func (h *Handlers) spawnAutoTrace(input hookPostToolUseInput, localCWD string, commit hookCommit) bool {
	sem := h.hookSem
	if sem != nil {
		select {
		case sem <- struct{}{}:
		default:
			if h.logger != nil {
				h.logger.Warn("auto-trace dropped: concurrency limit reached",
					"max_concurrent", cap(sem),
					"commit", truncateHook(commit.subject, 60))
			}
			return false
		}
	}

	run := h.autoTraceCommit
	if h.autoTraceFn != nil {
		run = h.autoTraceFn
	}

	h.hookWg.Add(1)
	go func() {
		defer h.hookWg.Done()
		if sem != nil {
			defer func() { <-sem }()
		}
		run(input, localCWD, commit)
	}()
	return true
}

// WaitHooks waits for all in-flight background hook goroutines (such as
// autoTraceCommit) to complete, or returns ctx.Err() if ctx expires first.
func (h *Handlers) WaitHooks(ctx context.Context) error {
	done := make(chan struct{})
	go func() {
		h.hookWg.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// autoTraceCommit records a decision for a git commit in the background.
// Uses the default org (uuid.Nil) and "admin" agent since hook endpoints
// are unauthenticated.
//
// Enrichments over a bare trace:
//   - Evidence: file paths in the recorded commit
//   - Task: branch name (common prefixes stripped)
//   - Reasoning: commit message body (lines after the subject), if present
//   - Confidence: 0.5 (mechanical auto-trace, not a judgment call)
func (h *Handlers) autoTraceCommit(input hookPostToolUseInput, localCWD string, commit hookCommit) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	project := inferProjectFromHook(localCWD, input.RepoURL)
	if project == "" {
		h.logger.Warn("auto-trace skipped: could not detect project from cwd or repo_url",
			"cwd", localCWD, "repo_url_present", input.RepoURL != "")
		return
	}

	// Extract reasoning from the commit body. Fall back to generic label.
	reasoning := "auto-traced from git commit via IDE hook"
	body, diff := commit.details(ctx, localCWD)
	if body != "" {
		reasoning = body
	}

	// Build evidence from the changed file list.
	var evidence []model.TraceEvidence
	if diff != "" {
		sourceURI := "git:diff"
		evidence = append(evidence, model.TraceEvidence{
			SourceType: "tool_output",
			SourceURI:  &sourceURI,
			Content:    diff,
		})
	}

	// Use branch name (stripped of prefix) as the task label.
	agentCtx := map[string]any{
		"source":  "auto-hook",
		"tool":    "ide-hook",
		"project": project,
	}
	if task := gitBranchTask(localCWD); task != "" {
		agentCtx["task"] = task
	}

	orgID := uuid.Nil
	agentID := "admin"

	traceInput := decisions.TraceInput{
		AgentID: agentID,
		Decision: model.TraceDecision{
			DecisionType: "implementation",
			Outcome:      commit.subject,
			Confidence:   0.5,
			Reasoning:    &reasoning,
			Evidence:     evidence,
		},
		AgentContext: agentCtx,
		AuditMeta: &ctxutil.AuditMeta{
			RequestID:    uuid.NewString(),
			OrgID:        orgID,
			ActorAgentID: agentID,
			ActorRole:    string(model.RoleAdmin),
			HTTPMethod:   "HOOK",
			Endpoint:     "hooks/post-tool-use:auto-trace",
		},
	}

	if _, err := h.decisionSvc.Trace(ctx, orgID, traceInput); err != nil {
		// A completeness-gate rejection (#715) is operator policy working as
		// intended, not a failure. Log it at info so it shows up but doesn't
		// look like infra distress in the noisy auto-trace path.
		if rej := decisions.AsCompletenessRejection(err); rej != nil {
			h.logger.Info("auto-trace skipped by completeness gate",
				"score", rej.Score,
				"threshold", rej.Threshold,
				"decision_type", rej.DecisionType,
				"commit", truncateHook(commit.subject, 60),
			)
		} else {
			h.logger.Warn("auto-trace failed", "error", err, "commit", truncateHook(commit.subject, 60))
		}
	} else {
		h.hookChecks.ClearProjectEmpty(project)
	}
}

// validateHookCWD validates a client-supplied working directory before passing
// it to `git -C`. It requires a non-empty, NUL-free, absolute, clean path with
// no parent-directory ("..") traversal segments that resolves to an existing
// directory on disk.
func validateHookCWD(cwd string) (string, bool) {
	if cwd == "" || strings.ContainsRune(cwd, 0) {
		return "", false
	}
	if !filepath.IsAbs(cwd) {
		return "", false
	}
	for _, seg := range strings.Split(filepath.ToSlash(cwd), "/") {
		if seg == ".." {
			return "", false
		}
	}
	clean := filepath.Clean(cwd)
	if !filepath.IsAbs(clean) || strings.HasPrefix(clean, "-") {
		return "", false
	}
	info, err := os.Stat(clean)
	if err != nil || !info.IsDir() {
		return "", false
	}
	return clean, true
}

// isLoopbackIP reports whether host parses as a loopback IP address.
func isLoopbackIP(host string) bool {
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// isLoopbackRemoteAddr reports whether remoteAddr refers to a loopback peer
// (127.0.0.0/8 or ::1). Returns false for empty, malformed, or remote values.
func isLoopbackRemoteAddr(remoteAddr string) bool {
	if remoteAddr == "" {
		return false
	}
	host := remoteAddr
	if h, _, err := net.SplitHostPort(remoteAddr); err == nil {
		host = h
	}
	return isLoopbackIP(host)
}

// hookLocalCWD returns a validated local working directory only when the hook
// request originated from a loopback address. When hooks are exposed remotely
// (e.g., via AKASHI_HOOKS_API_KEY or behind a proxy), this returns "" so the
// server never runs local `git -C` on untrusted client-supplied paths and
// instead relies on repo_url / explicit payload metadata.
func (h *Handlers) hookLocalCWD(r *http.Request, cwd string) string {
	if r == nil || !isLoopbackRemoteAddr(r.RemoteAddr) {
		return ""
	}
	if h.trustProxy && !isLoopbackIP(clientIP(r, true)) {
		return ""
	}
	clean, ok := validateHookCWD(cwd)
	if !ok {
		return ""
	}
	return clean
}

// Only a local Git lookup supplies an ID. A command fallback can
// supply a subject, but never a revision for the server to inspect.
type hookCommit struct {
	id, subject string
}

func readHookCommit(cwd string) hookCommit {
	clean, ok := validateHookCWD(cwd)
	if !ok {
		return hookCommit{}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "git", "-C", clean, "log", "-1", "--no-show-signature", "--no-notes", "--format=%H%x00%s").Output()
	if err != nil {
		return hookCommit{}
	}
	id, subject, ok := strings.Cut(string(out), "\x00")
	if !ok || strings.TrimSpace(subject) == "" {
		return hookCommit{}
	}
	return hookCommit{id: id, subject: strings.TrimSpace(subject)}
}

// HEAD may have advanced by the time this background job runs. Read
// the body and committed files together, excluding working tree edits.
func (c hookCommit) details(parent context.Context, cwd string) (body, files string) {
	if c.id == "" {
		return "", ""
	}
	clean, ok := validateHookCWD(cwd)
	if !ok {
		return "", ""
	}
	ctx, cancel := context.WithTimeout(parent, 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "git", "-C", clean, "show", "--no-show-signature", "--no-notes", "--format=%b%x00", "--name-only", "--diff-merges=first-parent", c.id, "--").Output()
	if err != nil {
		return "", ""
	}
	body, files, _ = strings.Cut(string(out), "\x00")
	return strings.TrimSpace(body), strings.Trim(files, "\r\n")
}

// gitBranchTask returns the current branch name with common prefixes
// (feature/, fix/, evanvolgas/, etc.) stripped, suitable for use as a
// task label. Returns "" on error or detached HEAD.
func gitBranchTask(cwd string) string {
	clean, ok := validateHookCWD(cwd)
	if !ok {
		return ""
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "git", "-C", clean, "branch", "--show-current").Output()
	if err != nil {
		return ""
	}
	branch := strings.TrimSpace(string(out))
	if branch == "" {
		return "" // detached HEAD
	}
	return stripBranchPrefix(branch)
}

// stripBranchPrefix removes conventional workflow prefixes so the task
// label reflects the intent, not the branching convention. Only known
// prefixes are stripped — unknown prefixes (usernames, "release/", etc.)
// are left intact to preserve meaningful context in the audit trail.
func stripBranchPrefix(branch string) string {
	prefixes := []string{
		"feature/", "feat/", "fix/", "bugfix/", "hotfix/",
		"chore/", "refactor/", "docs/", "test/",
	}
	for _, p := range prefixes {
		if strings.HasPrefix(branch, p) && len(branch) > len(p) {
			return branch[len(p):]
		}
	}
	return branch
}

// branchHashRe matches a bare commit-hash-shaped branch name (7–40 hex chars).
// Such names carry no task-label meaning and should be suppressed from the
// session-start suggestion.
var branchHashRe = regexp.MustCompile(`^[0-9a-f]{7,40}$`)

// suggestedTaskLabel returns a session-scoped task label derived from the
// current git branch, or "" when no meaningful label can be produced.
// Filters applied (in order):
//   - empty cwd, non-git dir, or detached HEAD → "" (via gitBranchTask)
//   - trunk branches (main / master / develop / trunk / HEAD) → ""
//   - bare commit-hash-shaped names (7–40 hex chars) → ""
//
// Anything else — including personal prefixes like "evanvolgas/…" and
// "release/v2.1" — is passed through so the agent sees the concrete label.
func suggestedTaskLabel(cwd string) string {
	label := gitBranchTask(cwd)
	if label == "" {
		return ""
	}
	switch strings.ToLower(label) {
	case "main", "master", "develop", "trunk", "head":
		return ""
	}
	if branchHashRe.MatchString(strings.ToLower(label)) {
		return ""
	}
	return label
}

// A reported confidence score is a poor summary once a reviewer has
// challenged or overridden a decision. Keep the warning in the same
// line so even a truncated handoff retains the review state.
func hookReviewLabel(d model.Decision, unavailable bool) string {
	switch {
	case unavailable:
		return "review unavailable, verify before use"
	case d.ConflictFate.Lost > 0:
		return "overridden, do not reuse"
	case d.AssessmentSummary.NeedsReview():
		if d.AssessmentSummary.Incorrect > d.AssessmentSummary.Total/2 {
			return "assessed incorrect, do not reuse"
		}
		return "mixed or partial feedback, verify before use"
	case d.ConflictCount > 0:
		return "open conflict, verify before use"
	case d.ConflictFate.ResolvedNoWinner > 0:
		return "closed without a winner, verify before use"
	default:
		return fmt.Sprintf("%.0f%% confidence", d.Confidence*100)
	}
}

// buildSessionContext creates a compact text summary of recent decisions and conflicts
// for injection into the IDE session context. When taskLabel is non-empty, a one-line
// hint is appended so the agent can use it as the task field in akashi_trace calls.
func (h *Handlers) buildSessionContext(ctx context.Context, project, taskLabel string) string {
	// Use the default org (uuid.Nil) for unauthenticated hook queries.
	orgID := uuid.Nil

	var parts []string

	// Query recent decisions.
	filters := model.QueryFilters{}
	if project != "" {
		filters.Project = &project
	}
	recent, _, err := h.db.QueryDecisions(ctx, orgID, model.QueryRequest{
		Filters:  filters,
		OrderBy:  "valid_from",
		OrderDir: "desc",
		Limit:    5,
	})
	historyUnavailable := err != nil
	if err != nil {
		h.logger.Debug("hook session-start: query decisions failed", "error", err)
		recent = nil
	}

	reviewUnavailable := false
	if len(recent) > 0 {
		if reviewErr := h.decisionSvc.EnrichHistory(ctx, orgID, recent, nil); reviewErr != nil {
			h.logger.Debug("hook session-start: review signals failed", "error", reviewErr)
			reviewUnavailable = true
		}
	}

	// Query open conflict groups — scoped by project when known and bounded
	// by sessionStartConflictWindow so old, long-unresolved disagreements
	// don't dominate the per-session nudge. The full list is still available
	// at /v1/conflicts.
	openStatus := "open"
	since := time.Now().Add(-sessionStartConflictWindow)
	groupFilter := storage.ConflictGroupFilters{
		Status:        &openStatus,
		DetectedSince: &since,
	}
	if project != "" {
		groupFilter.Project = &project
	}
	conflictGroups, err := h.db.ListConflictGroups(ctx, orgID, groupFilter, 5, 0)
	if err != nil {
		historyUnavailable = true
		h.logger.Debug("hook session-start: list conflict groups failed", "error", err)
		conflictGroups = nil
	}

	// True count of recent open conflict groups, so the header is honest when
	// the displayed list is truncated to 5. The same filter is applied to
	// both queries so the header number and the listed items always agree
	// on what "recent open" means.
	openCount, err := h.db.CountConflictGroups(ctx, orgID, groupFilter)
	if err != nil {
		historyUnavailable = true
		h.logger.Debug("hook session-start: count conflict groups failed", "error", err)
		openCount = len(conflictGroups)
	}

	// Track whether this project has any decision history.
	// Empty projects get a relaxed edit gate in HandleHookPreToolUse.
	if project != "" {
		if !historyUnavailable && len(recent) == 0 && openCount == 0 {
			h.hookChecks.MarkProjectEmpty(project)
		} else {
			h.hookChecks.ClearProjectEmpty(project)
		}
	}

	// Build header. The conflict label spells out the recency window so the
	// count is interpretable on its own — agents reading "5 open conflicts"
	// without context will assume "ever," but post-PR it means "in the last
	// N days." Older disagreements remain queryable at /v1/conflicts.
	windowDays := int(sessionStartConflictWindow / (24 * time.Hour))
	conflictsLabel := fmt.Sprintf("%d open conflicts (last %dd)", openCount, windowDays)
	if project != "" {
		parts = append(parts, fmt.Sprintf("[akashi] Project: %s | %d recent decisions | %s",
			project, len(recent), conflictsLabel))
	} else {
		parts = append(parts, fmt.Sprintf("[akashi] %d recent decisions | %s",
			len(recent), conflictsLabel))
	}

	if historyUnavailable {
		parts = append(parts, "Some history could not be loaded. Check for updates before acting.")
	}
	// Compact decision summaries.
	if len(recent) > 0 {
		parts = append(parts, "\nRecent decisions:")
		for _, d := range recent {
			age := time.Since(d.CreatedAt)
			ageStr := formatAge(age)
			line := fmt.Sprintf("- [%s] %s (%s) — %s ago",
				d.DecisionType, truncateHook(d.Outcome, 80), hookReviewLabel(d, reviewUnavailable), ageStr)
			parts = append(parts, line)
		}
	}

	// Conflict group summary — use the representative conflict for display.
	// When the count exceeds what we listed, surface "showing N of M" so
	// the agent knows the dashboard has more.
	if len(conflictGroups) > 0 {
		header := "\nOpen conflicts:"
		if openCount > len(conflictGroups) {
			header = fmt.Sprintf("\nOpen conflicts (showing %d of %d):", len(conflictGroups), openCount)
		}
		parts = append(parts, header)
		for _, g := range conflictGroups {
			severity := "unknown"
			explanation := ""
			if g.Representative != nil {
				if g.Representative.Severity != nil {
					severity = *g.Representative.Severity
				}
				if g.Representative.Explanation != nil {
					explanation = ": " + truncateHook(*g.Representative.Explanation, 80)
				}
			}
			parts = append(parts, fmt.Sprintf("- [%s] %s vs %s%s", severity, g.AgentA, g.AgentB, explanation))
		}
	}

	if taskLabel != "" {
		parts = append(parts, fmt.Sprintf(
			"\nSuggested task label for this session: %q (from current git branch).\nPass as the task field in akashi_trace calls to group related decisions.",
			taskLabel,
		))
	}

	parts = append(parts, "\nCall akashi_check before architecture/design decisions. Call akashi_trace after.")
	return strings.Join(parts, "\n")
}

// --- Helpers ---

var gitCommitRe = regexp.MustCompile(`\bgit\s+commit\b`)

func isEditTool(name string) bool {
	return name == "Edit" || name == "Write" || name == "MultiEdit"
}

func isBashTool(name string) bool {
	return name == "Bash"
}

func isAkashiTool(name string) bool {
	return strings.HasPrefix(name, "mcp__akashi__")
}

func isGitCommit(toolInput map[string]any) bool {
	cmd := extractCommand(toolInput)
	return gitCommitRe.MatchString(cmd)
}

func extractCommand(toolInput map[string]any) string {
	if cmd, ok := toolInput["command"].(string); ok {
		return cmd
	}
	return ""
}

// The IDE hook sends a quoted subject. For older clients, accept leading
// flags but never skip over the first message to a body or trailer.
var commitMsgRe = regexp.MustCompile(`\bgit[ \t]+commit(?:[ \t]+-[\w-]+)*?[ \t]+(?:-m|--message)[ \t]+(?:"([^"]*)"|'([^']*)')`)

func extractCommitMessage(command string) string {
	matches := commitMsgRe.FindStringSubmatch(command)
	if matches == nil {
		return ""
	}
	subject, _, _ := strings.Cut(matches[1]+matches[2], "\n")
	return strings.TrimSpace(subject)
}

// inferProjectFromCWD extracts a project name from a directory path using the
// git origin remote. Returns empty string when git detection fails. Does NOT
// fall back to directory basename — for orchestration tools like Conductor,
// the basename is a workspace name, not the repository name.
func inferProjectFromCWD(cwd string) string {
	if cwd == "" {
		return ""
	}
	return gitRepoNameFromPath(cwd)
}

// inferProjectFromHook resolves the project name from the hook payload using
// two server-verifiable signals, in order of preference:
//
//  1. cwd via `git -C <cwd> remote get-url origin` — only works when the
//     server can reach the same filesystem as the IDE (host installs).
//  2. repo_url — parsed locally without filesystem access. The hook script
//     resolves the remote on the host and injects this field, which is the
//     only reliable signal when akashi runs in Docker.
//
// Returns "" if neither signal yields a name. Both paths are considered
// trustworthy: cwd is verified by the server's own git invocation, and
// repo_url comes from the hook script (host shell), which is the same
// trust boundary that already injects agent_id.
func inferProjectFromHook(cwd, repoURL string) string {
	if name := inferProjectFromCWD(cwd); name != "" {
		return name
	}
	return model.ProjectFromOrigin(repoURL)
}

// gitRepoNameFromPath runs git to get the origin remote name for a path.
func gitRepoNameFromPath(path string) string {
	clean, ok := validateHookCWD(path)
	if !ok {
		return ""
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "git", "-C", clean, "remote", "get-url", "origin").Output()
	if err != nil {
		return ""
	}
	return model.ProjectFromOrigin(string(out))
}

func formatAge(d time.Duration) string {
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh", int(d.Hours()))
	default:
		return fmt.Sprintf("%dd", int(d.Hours()/24))
	}
}

// truncateHook truncates s to at most maxRunes runes, appending "..." if
// truncated. Operates on runes, not bytes, to avoid splitting multi-byte
// UTF-8 characters (e.g. CJK, emoji) mid-codepoint.
func truncateHook(s string, maxRunes int) string {
	runes := []rune(s)
	if len(runes) <= maxRunes {
		return s
	}
	return string(runes[:maxRunes]) + "..."
}

func writeHookJSON(w http.ResponseWriter, resp hookResponse) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	if err := json.NewEncoder(w).Encode(resp); err != nil {
		slog.Warn("failed to encode hook response", "error", err)
	}
}

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/ashita-ai/akashi/internal/conflicts"
	"github.com/ashita-ai/akashi/internal/search"
	"github.com/ashita-ai/akashi/internal/service/decisions"
	"github.com/ashita-ai/akashi/internal/service/embedding"
	"github.com/ashita-ai/akashi/internal/storage/sqlite"
)

func dispatch(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		return runServer()
	}
	switch args[0] {
	case "receipt":
		return runReceipt(args[1:], stdout, stderr)
	case "init":
		return runInit(args[1:], stdout, stderr)
	case "doctor":
		return runDoctor(args[1:], stdout, stderr)
	case "version", "--version", "-v":
		_, _ = fmt.Fprintf(stdout, "akashi-local %s\n", version)
		return 0
	case "help", "--help", "-h":
		printUsage(stdout)
		return 0
	default:
		_, _ = fmt.Fprintf(stderr, "unknown command %q\n\n", args[0])
		printUsage(stderr)
		return 2
	}
}

func printUsage(w io.Writer) {
	_, _ = fmt.Fprint(w, `akashi-local — self-contained Akashi MCP server backed by SQLite

Usage:
  akashi-local              Run the MCP server over stdio (default)
  akashi-local receipt      Prepare a plan or verify a signed grant or execution trail
  akashi-local init [flags] Register MCP config, initialize SQLite, and verify a round-trip check
  akashi-local doctor       Verify binary, SQLite DB, project scope, MCP config, and hooks
  akashi-local version      Print the binary version

Run 'akashi-local <command> -h' for command-specific flags.
`)
}

func resolveDBPath(explicit, home string) (string, error) {
	if explicit != "" {
		return explicit, nil
	}
	if env := strings.TrimSpace(os.Getenv("AKASHI_DB_PATH")); env != "" {
		return env, nil
	}
	if home == "" {
		var err error
		home, err = os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("cannot determine home directory: %w", err)
		}
	}
	return filepath.Join(home, ".akashi", "local.db"), nil
}

func resolveBinaryPath(override string) (string, error) {
	if override != "" {
		return filepath.Abs(override)
	}
	exe, err := os.Executable()
	if err != nil {
		return "", fmt.Errorf("resolve executable path: %w", err)
	}
	if resolved, err := filepath.EvalSymlinks(exe); err == nil {
		return resolved, nil
	}
	return exe, nil
}

func runInit(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("init", flag.ContinueOnError)
	fs.SetOutput(stderr)
	client := fs.String("client", "auto", "MCP client to configure: auto, claude, or cursor")
	scope := fs.String("scope", "project", "Configuration scope: project or user")
	dryRun := fs.Bool("dry-run", false, "Show planned changes without modifying files or creating the database")
	dbFlag := fs.String("db", "", "SQLite database path (defaults to AKASHI_DB_PATH or ~/.akashi/local.db)")
	cwdFlag := fs.String("cwd", "", "Working directory (defaults to current directory)")
	homeFlag := fs.String("home", "", "Override home directory (for testing)")
	binaryFlag := fs.String("binary", "", "Override akashi-local binary path written to MCP config")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}

	clientMode := strings.ToLower(strings.TrimSpace(*client))
	if clientMode != "auto" && clientMode != "claude" && clientMode != "cursor" {
		_, _ = fmt.Fprintf(stderr, "invalid --client %q: expected auto, claude, or cursor\n", *client)
		return 2
	}
	scopeMode := strings.ToLower(strings.TrimSpace(*scope))
	if scopeMode != "project" && scopeMode != "user" {
		_, _ = fmt.Fprintf(stderr, "invalid --scope %q: expected project or user\n", *scope)
		return 2
	}

	home := *homeFlag
	if home == "" {
		var err error
		home, err = os.UserHomeDir()
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "error: cannot determine home directory: %v\n", err)
			return 1
		}
	}
	cwd := *cwdFlag
	if cwd == "" {
		var err error
		cwd, err = os.Getwd()
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "error: cannot determine working directory: %v\n", err)
			return 1
		}
	}
	cwd, err := filepath.Abs(cwd)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "error: resolve working directory: %v\n", err)
		return 1
	}

	binPath, err := resolveBinaryPath(*binaryFlag)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "error: %v\n", err)
		return 1
	}
	dbPath, err := resolveDBPath(*dbFlag, home)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "error: %v\n", err)
		return 1
	}

	gitRoot, project := detectGitProject(cwd)
	baseDir := cwd
	if gitRoot != "" {
		baseDir = gitRoot
	}

	_, _ = fmt.Fprintf(stdout, "akashi-local init (%s)\n", version)
	_, _ = fmt.Fprintf(stdout, "  binary:  %s\n", binPath)
	_, _ = fmt.Fprintf(stdout, "  db:      %s\n", dbPath)
	if project != "" {
		_, _ = fmt.Fprintf(stdout, "  project: %s (from %s)\n", project, baseDir)
	} else {
		_, _ = fmt.Fprintf(stdout, "  project: none detected (not inside a Git repository)\n")
	}

	targets := selectMCPTargets(clientMode, scopeMode, baseDir, home)
	envMap := map[string]string{}
	if *dbFlag != "" || strings.TrimSpace(os.Getenv("AKASHI_DB_PATH")) != "" {
		envMap["AKASHI_DB_PATH"] = dbPath
	}

	for _, target := range targets {
		status, err := upsertMCPConfig(target.path, binPath, envMap, *dryRun)
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "error: configure %s (%s): %v\n", target.label, target.path, err)
			return 1
		}
		_, _ = fmt.Fprintf(stdout, "  [%s] %s -> %s\n", target.label, status, target.path)
	}

	if *dryRun {
		_, _ = fmt.Fprintf(stdout, "  [sqlite] dry-run: would open %s and verify akashi_check\n", dbPath)
		_, _ = fmt.Fprintln(stdout, "\nDry run complete. No files were modified.")
		return 0
	}

	probe, err := probeLocalDB(context.Background(), dbPath, project)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "error: verify SQLite database: %v\n", err)
		return 1
	}
	_, _ = fmt.Fprintf(stdout, "  [sqlite] ready (schema v%d, %d active decisions, round-trip check %s)\n",
		probe.schemaVersion, probe.activeDecisions, probe.checkDuration.Round(time.Millisecond))
	_, _ = fmt.Fprintln(stdout, "\nReady. Restart your MCP client to load akashi-local, or run 'akashi-local doctor' anytime.")
	return 0
}

type mcpTarget struct {
	label string
	path  string
}

func selectMCPTargets(clientMode, scopeMode, projectDir, home string) []mcpTarget {
	if scopeMode == "user" {
		switch clientMode {
		case "claude":
			return []mcpTarget{{label: "claude-user", path: filepath.Join(home, ".claude.json")}}
		case "cursor":
			return []mcpTarget{{label: "cursor-user", path: filepath.Join(home, ".cursor", "mcp.json")}}
		default:
			targets := []mcpTarget{{label: "claude-user", path: filepath.Join(home, ".claude.json")}}
			if dirExists(filepath.Join(home, ".cursor")) {
				targets = append(targets, mcpTarget{label: "cursor-user", path: filepath.Join(home, ".cursor", "mcp.json")})
			}
			return targets
		}
	}

	switch clientMode {
	case "claude":
		return []mcpTarget{{label: "claude", path: filepath.Join(projectDir, ".mcp.json")}}
	case "cursor":
		return []mcpTarget{{label: "cursor", path: filepath.Join(projectDir, ".cursor", "mcp.json")}}
	default:
		targets := []mcpTarget{{label: "claude", path: filepath.Join(projectDir, ".mcp.json")}}
		if dirExists(filepath.Join(projectDir, ".cursor")) {
			targets = append(targets, mcpTarget{label: "cursor", path: filepath.Join(projectDir, ".cursor", "mcp.json")})
		}
		return targets
	}
}

func upsertMCPConfig(path, binPath string, envMap map[string]string, dryRun bool) (string, error) {
	root := map[string]any{}
	original, err := os.ReadFile(path) // #nosec G304 -- path is selected by selectMCPTargets from cwd/home
	existed := err == nil
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	if existed && len(bytes.TrimSpace(original)) > 0 {
		if err := json.Unmarshal(original, &root); err != nil {
			return "", fmt.Errorf("invalid JSON in %s: %w", path, err)
		}
	}

	serversRaw, ok := root["mcpServers"]
	var servers map[string]any
	if !ok || serversRaw == nil {
		servers = map[string]any{}
	} else {
		var valid bool
		servers, valid = serversRaw.(map[string]any)
		if !valid {
			return "", fmt.Errorf("expected object for mcpServers in %s", path)
		}
	}

	desired := map[string]any{
		"command": binPath,
		"args":    []any{},
	}
	if len(envMap) > 0 {
		envAny := make(map[string]any, len(envMap))
		for k, v := range envMap {
			envAny[k] = v
		}
		desired["env"] = envAny
	}

	if existing, ok := servers["akashi"]; ok {
		wantBytes, _ := json.Marshal(desired)
		haveBytes, _ := json.Marshal(existing)
		if bytes.Equal(wantBytes, haveBytes) {
			return "already configured", nil
		}
	}

	if dryRun {
		if existed {
			return "dry-run: would update mcpServers.akashi (with .bak backup)", nil
		}
		return "dry-run: would create MCP config", nil
	}

	servers["akashi"] = desired
	root["mcpServers"] = servers

	encoded, err := json.MarshalIndent(root, "", "  ")
	if err != nil {
		return "", err
	}
	encoded = append(encoded, '\n')

	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return "", err
	}
	if existed {
		backupPath := path + ".bak"
		if err := writeFileAtomic(backupPath, original, 0o600); err != nil {
			return "", fmt.Errorf("write backup %s: %w", backupPath, err)
		}
	}
	if err := writeFileAtomic(path, encoded, 0o644); err != nil {
		return "", err
	}
	if existed {
		return "updated (backup at " + filepath.Base(path) + ".bak)", nil
	}
	return "created", nil
}

func writeFileAtomic(path string, data []byte, mode os.FileMode) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".akashi-tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(mode); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		return err
	}
	cleanup = false
	return nil
}

type dbProbeResult struct {
	schemaVersion   int
	activeDecisions int
	checkDuration   time.Duration
}

func probeLocalDB(ctx context.Context, dbPath, project string) (dbProbeResult, error) {
	silent := slog.New(slog.NewTextHandler(io.Discard, nil))
	db, err := sqlite.New(ctx, dbPath, silent)
	if err != nil {
		return dbProbeResult{}, err
	}
	defer db.Close(ctx)

	if err := db.EnsureDefaultOrg(ctx); err != nil {
		return dbProbeResult{}, err
	}

	var res dbProbeResult
	if err := db.RawDB().QueryRowContext(ctx, "PRAGMA user_version").Scan(&res.schemaVersion); err != nil {
		return dbProbeResult{}, fmt.Errorf("read schema version: %w", err)
	}
	if err := db.RawDB().QueryRowContext(ctx, "SELECT COUNT(*) FROM decisions WHERE org_id = ? AND valid_to IS NULL", uuid.Nil.String()).Scan(&res.activeDecisions); err != nil {
		return dbProbeResult{}, fmt.Errorf("count active decisions: %w", err)
	}

	embedder := embedding.NewNoopProvider(1536)
	searcher := search.NewLocalSearcher(db.RawDB())
	scorer := conflicts.NewLiteScorer(db.RawDB(), silent)
	svc := decisions.New(db, embedder, searcher, silent, scorer)

	start := time.Now()
	_, err = svc.Check(ctx, uuid.Nil, decisions.CheckInput{
		Project: project,
		Query:   "akashi_local_health_probe",
		Limit:   1,
	})
	res.checkDuration = time.Since(start)
	if err != nil {
		return dbProbeResult{}, fmt.Errorf("round-trip check failed: %w", err)
	}
	return res, nil
}

func runDoctor(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("doctor", flag.ContinueOnError)
	fs.SetOutput(stderr)
	dbFlag := fs.String("db", "", "SQLite database path (defaults to AKASHI_DB_PATH or ~/.akashi/local.db)")
	cwdFlag := fs.String("cwd", "", "Working directory (defaults to current directory)")
	homeFlag := fs.String("home", "", "Override home directory (for testing)")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}

	home := *homeFlag
	if home == "" {
		var err error
		home, err = os.UserHomeDir()
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "error: cannot determine home directory: %v\n", err)
			return 1
		}
	}
	cwd := *cwdFlag
	if cwd == "" {
		var err error
		cwd, err = os.Getwd()
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "error: cannot determine working directory: %v\n", err)
			return 1
		}
	}
	cwd, err := filepath.Abs(cwd)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "error: resolve working directory: %v\n", err)
		return 1
	}

	failed := false
	report := func(status, label, detail string) {
		if status == "FAIL" {
			failed = true
		}
		_, _ = fmt.Fprintf(stdout, "[%-4s] %-10s %s\n", status, label, detail)
	}

	binPath, err := resolveBinaryPath("")
	if err != nil {
		report("WARN", "binary", err.Error())
	} else {
		report("OK", "binary", fmt.Sprintf("%s (version %s)", binPath, version))
	}

	gitRoot, project := detectGitProject(cwd)
	baseDir := cwd
	if gitRoot != "" {
		baseDir = gitRoot
		report("OK", "project", fmt.Sprintf("%s (git root %s)", project, gitRoot))
	} else {
		report("WARN", "project", fmt.Sprintf("not in a Git repository (%s); pass project explicitly in MCP calls", cwd))
	}

	dbPath, err := resolveDBPath(*dbFlag, home)
	if err != nil {
		report("FAIL", "sqlite", err.Error())
	} else if _, statErr := os.Stat(dbPath); errors.Is(statErr, os.ErrNotExist) {
		report("WARN", "sqlite", fmt.Sprintf("%s does not exist yet (run 'akashi-local init')", dbPath))
	} else if statErr != nil {
		report("FAIL", "sqlite", fmt.Sprintf("cannot stat %s: %v", dbPath, statErr))
	} else if probe, probeErr := probeLocalDB(context.Background(), dbPath, project); probeErr != nil {
		report("FAIL", "sqlite", fmt.Sprintf("%s: %v", dbPath, probeErr))
	} else {
		report("OK", "sqlite", fmt.Sprintf("%s (schema v%d, %d active decisions, check %s)",
			dbPath, probe.schemaVersion, probe.activeDecisions, probe.checkDuration.Round(time.Millisecond)))
	}

	candidates := []mcpTarget{
		{label: "claude-project", path: filepath.Join(baseDir, ".mcp.json")},
		{label: "cursor-project", path: filepath.Join(baseDir, ".cursor", "mcp.json")},
		{label: "claude-user", path: filepath.Join(home, ".claude.json")},
		{label: "cursor-user", path: filepath.Join(home, ".cursor", "mcp.json")},
	}
	foundMCP := false
	for _, c := range candidates {
		entry, found, checkErr := inspectMCPConfig(c.path)
		if checkErr != nil {
			report("FAIL", "mcp", fmt.Sprintf("%s (%s): %v", c.label, c.path, checkErr))
			continue
		}
		if !found {
			continue
		}
		foundMCP = true
		if entry.command == "" && entry.url != "" {
			parsed, parseErr := url.Parse(entry.url)
			if parseErr != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
				report("FAIL", "mcp", fmt.Sprintf("%s (%s): invalid MCP server URL", c.label, c.path))
				continue
			}
			redacted := parsed.Scheme + "://" + parsed.Host + parsed.Path
			report("OK", "mcp", fmt.Sprintf("%s (%s) -> %s (http)", c.label, c.path, redacted))
			continue
		}
		if entry.command == "" {
			report("FAIL", "mcp", fmt.Sprintf("%s (%s): akashi entry has empty command", c.label, c.path))
			continue
		}
		if filepath.IsAbs(entry.command) {
			if _, statErr := os.Stat(entry.command); statErr != nil {
				report("FAIL", "mcp", fmt.Sprintf("%s (%s): registered command not found: %s", c.label, c.path, entry.command))
				continue
			}
		} else if _, lookErr := exec.LookPath(entry.command); lookErr != nil {
			report("FAIL", "mcp", fmt.Sprintf("%s (%s): registered command not in PATH: %s", c.label, c.path, entry.command))
			continue
		}
		report("OK", "mcp", fmt.Sprintf("%s (%s) -> %s", c.label, c.path, entry.command))
	}
	if !foundMCP {
		report("WARN", "mcp", "no akashi MCP registration found (run 'akashi-local init')")
	}

	hookPath := filepath.Join(home, ".claude", "hooks", "akashi-hook.sh")
	hooksInstalled := false
	if _, statErr := os.Stat(hookPath); statErr == nil {
		hooksInstalled = true
		scopeNote := detectHookScope(home)
		keyNote := "hooks.key missing"
		if info, keyErr := os.Stat(filepath.Join(home, ".akashi", "hooks.key")); keyErr == nil && info.Size() > 0 {
			keyNote = "hooks.key configured"
		}
		report("OK", "hooks", fmt.Sprintf("%s installed (%s, %s)", hookPath, scopeNote, keyNote))
		if pausedPath := detectHookPauseFile(home); pausedPath != "" {
			report("WARN", "hooks", fmt.Sprintf("paused by %s (remove file to resume)", pausedPath))
		}
	} else {
		report("OK", "hooks", "not installed (optional; used with full HTTP server)")
	}

	serverURL := strings.TrimRight(strings.TrimSpace(os.Getenv("AKASHI_URL")), "/")
	if serverURL == "" && hooksInstalled {
		serverURL = "http://localhost:8080"
	}
	if serverURL != "" {
		status, detail := probeHTTPServer(context.Background(), serverURL)
		report(status, "server", detail)
	}

	if failed {
		return 1
	}
	return 0
}

func detectHookScope(home string) string {
	if s := strings.TrimSpace(os.Getenv("AKASHI_HOOK_SCOPE")); s != "" {
		return "AKASHI_HOOK_SCOPE=" + s
	}
	scopePath := filepath.Join(home, ".akashi", "hook-scope")
	if data, err := os.ReadFile(scopePath); err == nil { // #nosec G304 -- fixed path under user home
		if s := strings.TrimSpace(string(data)); s != "" {
			return fmt.Sprintf("scope=%s (~/.akashi/hook-scope)", s)
		}
	}
	return "all edits"
}

func detectHookPauseFile(home string) string {
	claudeDir := strings.TrimSpace(os.Getenv("CLAUDE_CONFIG_DIR"))
	if claudeDir == "" {
		claudeDir = filepath.Join(home, ".claude")
	}
	for _, candidate := range []string{
		filepath.Join(home, ".akashi", "paused"),
		filepath.Join(claudeDir, "akashi-off"),
	} {
		if _, err := os.Stat(candidate); err == nil {
			return candidate
		}
	}
	return ""
}

func probeHTTPServer(ctx context.Context, baseURL string) (status, detail string) {
	parsed, err := url.Parse(baseURL)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		return "WARN", fmt.Sprintf("invalid AKASHI_URL %q", baseURL)
	}
	reqCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, baseURL+"/health", nil) // #nosec G704 -- URL is validated http/https from user AKASHI_URL or localhost
	if err != nil {
		return "WARN", fmt.Sprintf("%s: %v", baseURL, err)
	}
	client := &http.Client{Timeout: 2 * time.Second}
	resp, err := client.Do(req) // #nosec G704 -- URL is validated http/https from user AKASHI_URL or localhost
	if err != nil {
		return "WARN", fmt.Sprintf("%s unreachable (%v)", baseURL, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return "WARN", fmt.Sprintf("%s returned HTTP %d", baseURL, resp.StatusCode)
	}
	var body struct {
		Data struct {
			Status  string `json:"status"`
			Version string `json:"version"`
		} `json:"data"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 16<<10)).Decode(&body); err != nil {
		return "OK", fmt.Sprintf("%s reachable (HTTP 200)", baseURL)
	}
	ver := body.Data.Version
	if ver == "" {
		ver = "unknown"
	}
	st := body.Data.Status
	if st == "" {
		st = "ok"
	}
	return "OK", fmt.Sprintf("%s (%s, version %s)", baseURL, st, ver)
}

type mcpEntry struct {
	command string
	url     string
}

func inspectMCPConfig(path string) (entry mcpEntry, found bool, err error) {
	data, err := os.ReadFile(path) // #nosec G304 -- path is a fixed client config location under cwd/home
	if errors.Is(err, os.ErrNotExist) {
		return mcpEntry{}, false, nil
	}
	if err != nil {
		return mcpEntry{}, false, err
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return mcpEntry{}, false, nil
	}
	var root map[string]any
	if err := json.Unmarshal(data, &root); err != nil {
		return mcpEntry{}, false, fmt.Errorf("invalid JSON: %w", err)
	}
	servers, ok := root["mcpServers"].(map[string]any)
	if !ok {
		return mcpEntry{}, false, nil
	}
	raw, ok := servers["akashi"].(map[string]any)
	if !ok {
		return mcpEntry{}, false, nil
	}
	cmd, _ := raw["command"].(string)
	rawURL, _ := raw["url"].(string)
	if strings.TrimSpace(rawURL) == "" {
		rawURL, _ = raw["serverUrl"].(string)
	}
	return mcpEntry{
		command: strings.TrimSpace(cmd),
		url:     strings.TrimSpace(rawURL),
	}, true, nil
}

func detectGitProject(cwd string) (root, project string) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "git", "-C", cwd, "rev-parse", "--show-toplevel").Output()
	if err != nil {
		return "", ""
	}
	root = strings.TrimSpace(string(out))
	if root == "" {
		return "", ""
	}
	if remoteOut, err := exec.CommandContext(ctx, "git", "-C", root, "remote", "get-url", "origin").Output(); err == nil {
		if name := parseRepoBasename(strings.TrimSpace(string(remoteOut))); name != "" {
			return root, name
		}
	}
	return root, filepath.Base(root)
}

func parseRepoBasename(remote string) string {
	if remote == "" {
		return ""
	}
	path := remote
	if u, err := url.Parse(remote); err == nil && u.Path != "" {
		path = u.Path
	}
	path = strings.TrimSuffix(strings.TrimRight(path, "/"), ".git")
	if idx := strings.LastIndexAny(path, "/:"); idx >= 0 {
		path = path[idx+1:]
	}
	if path == "" || path == "." || path == ".." {
		return ""
	}
	return path
}

func dirExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}

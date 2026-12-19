package model

import (
	"net/url"
	"path"
	"regexp"
	"strings"
	"unicode"
)

// IsAutoHook reports whether an IDE hook recorded a Git commit.
// Legacy traces kept client attribution at the top level.
func IsAutoHook(ctx map[string]any) bool {
	client, _ := ctx["client"].(map[string]any)
	return ctx["source"] == "auto-hook" || client["source"] == "auto-hook"
}

var gitByline = regexp.MustCompile(`(?i)^(co-authored-by|signed-off-by|reviewed-by|acked-by|tested-by):[ \t]+[^<>\r\n]+[ \t]+<[^<>\s@]+@[^<>\s@]+>$`)

// WithoutGitTrailers drops complete trailing attribution lines for
// comparisons and previews. Keep the original record for audit.
func WithoutGitTrailers(outcome string) string {
	text := strings.TrimSpace(outcome)
	for strings.HasSuffix(text, ">") {
		start := strings.LastIndexByte(text, '\n') + 1
		if !gitByline.MatchString(strings.TrimSpace(text[start:])) {
			break
		}
		text = strings.TrimSpace(text[:start])
	}
	return text
}

// ProjectFromRemote accepts Git URLs and scp-style remotes. MCP input
// cannot use an arbitrary local path as proof of a repository.
func ProjectFromRemote(raw string) string { return gitProject(raw, false) }

// ProjectFromOrigin also accepts local Git paths and the plain repository
// basename sent by IDE hooks. HTTP trace context supports both forms.
func ProjectFromOrigin(raw string) string { return gitProject(raw, true) }

var remoteName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)

func gitProject(raw string, allowPath bool) string {
	raw = strings.TrimSpace(raw)
	if i := strings.IndexAny(raw, "?#"); i >= 0 {
		raw = raw[:i]
	}
	if strings.Contains(raw, "://") {
		u, err := url.Parse(raw)
		if err != nil || u.Scheme == "" || (u.Hostname() == "" && u.Scheme != "file") {
			return ""
		}
		raw = u.Path
	} else if host, repo, ok := strings.Cut(raw, ":"); ok && !strings.Contains(host, "/") {
		if host == "" || strings.ContainsAny(host, " \t\r\n") {
			return ""
		}
		raw = repo
	} else if !allowPath {
		return ""
	}
	// Remove the suffix after taking the last segment so a trailing
	// /.git can't turn the parent directory into a project.
	name := strings.TrimSuffix(path.Base(raw), ".git")
	if !allowPath && !remoteName.MatchString(name) {
		return ""
	}
	switch name {
	case "", ".", "..", "*":
		return ""
	}
	if strings.ContainsAny(name, "/\\:@") || strings.IndexFunc(name, func(r rune) bool { return !unicode.IsPrint(r) }) >= 0 {
		return ""
	}
	return name
}

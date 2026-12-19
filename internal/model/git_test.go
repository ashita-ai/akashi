package model_test

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/ashita-ai/akashi/internal/model"
)

func TestProjectFromRemote(t *testing.T) {
	tests := []struct {
		name    string
		repoURL string
		want    string
	}{
		// Accepted inputs.
		{"SSH with .git", "git@github.com:ArdentAILabs/mono.git", "mono"},
		{"SSH without .git", "git@github.com:ArdentAILabs/mono", "mono"},
		{"HTTPS with .git", "https://github.com/ArdentAILabs/mono.git", "mono"},
		{"HTTPS without .git", "https://github.com/ArdentAILabs/mono", "mono"},
		{"HTTPS with trailing slash", "https://github.com/org/repo/", "repo"},
		{"HTTPS with port", "https://github.com:443/org/repo.git", "repo"},
		{"ssh scheme URL", "ssh://git@github.com/org/repo.git", "repo"},
		{"file scheme URL", "file:///srv/git/mirror/repo.git", "repo"},
		{"nested GitLab path", "git@gitlab.com:team/subgroup/repo.git", "repo"},
		{"whitespace trimmed", "  https://github.com/org/repo.git\n", "repo"},
		// Query strings and fragments must be stripped, not pass through.
		{"query string stripped", "https://github.com/org/repo.git?foo=bar", "repo"},
		{"fragment stripped", "https://github.com/org/repo.git#readme", "repo"},
		{"scp query", "git@forge:org/payments.git?tracking=discard#readme", "payments"},
		{"scp fragment", "forge:payments.git#documentation", "payments"},
		{"no repository after team", "https://forge/team/.git", ""},
		{"no path before query", "https://forge?next=/payments.git", ""},
		{"scheme in query", "git@forge:org/payments.git?next=https://example.org/work.git", "payments"},
		{"malformed scheme", "https:///team/payments.git", ""},
		{"parent path", "git@forge:org/../", ""},
		{"query without .git", "https://github.com/org/repo?utm=x", "repo"},
		// Rejected inputs — each previously slipped through and became a
		// garbage entry in decisions.project / project_links.
		{"empty returns empty", "", ""},
		{"whitespace only returns empty", "   ", ""},
		{"no separator returns empty", "just-a-name", ""},
		{"only separator returns empty", "/", ""},
		{"bare filesystem path rejected", "/etc/passwd", ""},
		{"scheme with no path rejected", "https://", ""},
		{"lone colon rejected", "a:", ""},
		{"leading colon rejected", ":b", ""},
		{"double colon rejected", "::", ""},
		{"SSH with empty path rejected", "git@host:", ""},
		{"SSH pointing at .git only rejected", "git@host:.git", ""},
		{"SSH pointing at dot rejected", "git@host:.", ""},
		{"path traversal rejected", "foo/..", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, model.ProjectFromRemote(tt.repoURL))
			if tt.want != "" {
				assert.Equal(t, tt.want, model.ProjectFromOrigin(tt.repoURL))
			}
		})
	}
}

func TestProjectFromOrigin(t *testing.T) {
	tests := []struct {
		name string
		url  string
		want string
	}{
		{"remote basename from installed hook", "widget.git", "widget"},
		{"scp suffix", "git@forge:team/widget.git?extra=ignore", "widget"},
		{"missing SSH path", "git@host:", ""},
		{"repo missing", "git@forge:team/.git", ""},
		{"plain path", "/home/user/repos/akashi", "akashi"},
		{"empty", "", ""},
		{"whitespace only", "   ", ""},
		{"dot", "..", ""},
		{"wildcard", "*", ""},
		{"control", "dir/name\x1b[2J", ""},
		{"unprintable text", "name\u202e", ""},
		{"unicode basename", "dir/日本語.git", "日本語"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := model.ProjectFromOrigin(tt.url)
			assert.Equal(t, tt.want, got)
		})
	}
}

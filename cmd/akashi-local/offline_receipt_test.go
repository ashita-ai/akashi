package main

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/ashita-ai/akashi/receipt"
)

func runOffline(t testing.TB, want int, args ...string) []byte {
	t.Helper()
	var out, diag bytes.Buffer
	got := dispatch(append([]string{"receipt"}, args...), &out, &diag)
	require.Equal(t, want, got, "%v: %s", args, diag.String())
	if want != 0 {
		require.Empty(t, out.Bytes())
		require.NotEmpty(t, diag.Bytes())
	} else {
		require.Empty(t, diag.Bytes())
	}
	return out.Bytes()
}

func TestSeparateSignersAndOfflineReview(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("AKASHI_DB_PATH", filepath.Join(dir, "must-not-exist"))
	write := func(name string, data []byte) string {
		file := filepath.Join(dir, name)
		require.NoError(t, os.WriteFile(file, data, 0600))
		return file
	}
	doc := func(name string, value any) string {
		data, err := json.Marshal(value)
		require.NoError(t, err)
		return write(name, data)
	}
	p := receipt.Policy{Scope: receipt.Scope{OrgID: uuid.New(), Project: "release <test>", AgentID: "builder", Action: "stage", Resource: "package/1"}, MaxSeconds: 600}
	var keys [4]ed25519.PrivateKey
	for j, dst := range []*ed25519.PublicKey{&p.Requester, &p.Approver, &p.Executor, &p.Observer} {
		pub, key, err := ed25519.GenerateKey(rand.Reader)
		require.NoError(t, err)
		*dst, keys[j] = pub, key
	}
	op, state, obs := []byte("release"), []byte("previous"), []byte("new")
	plan := receipt.Plan{Scope: p.Scope, RolesSHA256: p.RolesDigest(), DecisionID: uuid.New(), RequestID: uuid.New(),
		ContentHash: "v2:" + receipt.Digest([]byte("decision")), OperationSHA256: receipt.Digest(op), StateSHA256: receipt.Digest(state), ExpectedObservationSHA256: receipt.Digest(obs)}
	base := []string{"--plan", doc("plan", plan), "--policy", doc("policy", p), "--operation", write("operation", op), "--state", write("state", state), "--expected", write("expected", obs)}
	at := time.Now().Unix()
	secs := func(i int64) string { return strconv.FormatInt(at+i, 10) }
	// Use real Ed25519 signatures, produced outside the CLI. Wrong keys,
	// changed inputs and extra or missing bytes must fail before any output.
	sign := func(j int, role string, extra ...string) string {
		t.Helper()
		params := append([]string{"--at", secs(0)}, base...)
		params = append(params, extra...)
		data := runOffline(t, 0, append([]string{"prepare", role}, params...)...)
		require.True(t, bytes.HasPrefix(data, []byte("akashi/action/v1/"+role+"\n")))
		require.False(t, bytes.HasSuffix(data, []byte("\n")))
		sig := ed25519.Sign(keys[j], data)
		attach := append([]string{"attach", role, "--signature", filepath.Join(dir, "sig")}, params...)
		for _, invalid := range [][]byte{ed25519.Sign(keys[(j+1)%4], data), sig[:63], append(sig, 0)} {
			write("sig", invalid)
			runOffline(t, 1, attach...)
		}
		write("sig", sig)
		write("state", []byte("changed"))
		runOffline(t, 1, attach...)
		write("state", state)
		return write(role, runOffline(t, 0, attach...))
	}
	request := sign(0, "request")
	grant := sign(1, "approval", "--expires-at", secs(300), request)
	output := write("output", []byte("staged"))
	execution := sign(2, "execution", "--output", output, "--result", "applied", grant)
	observation := write("observed", obs)
	trail := sign(3, "observation", "--output", output, "--observation", observation, execution)
	review := append([]string{"review", "--output", output, "--observation", observation}, base...)
	audit := func(want int, strict bool) []byte {
		args := append([]string{}, review...)
		if strict {
			args = append(args, "--require-applied")
		}
		return runOffline(t, want, append(args, trail)...)
	}
	htmlReview := func(want int) string {
		params := append([]string{"review", "--format", "html"}, review[1:]...)
		return string(runOffline(t, want, append(params, trail)...))
	}
	page := htmlReview(0)
	require.Contains(t, page, "Matches the expected result")
	require.Contains(t, page, receipt.Digest(p.Executor))
	require.Contains(t, page, "release &lt;test&gt;")
	require.NotContains(t, page, "release <test>")
	require.NotContains(t, page, "<script")
	require.Contains(t, page, `class="result match"`)
	var report map[string]any
	require.NoError(t, json.Unmarshal(audit(0, true), &report))
	require.Equal(t, "archived_trail_verified", report["status"])
	require.Equal(t, false, report["current_decision_checked"])
	require.Equal(t, true, report["observation_matches"])
	require.Equal(t, float64(at+300), report["expires_at"])
	require.Equal(t, map[string]any{
		"requester": receipt.Digest(p.Requester), "approver": receipt.Digest(p.Approver),
		"executor": receipt.Digest(p.Executor), "observer": receipt.Digest(p.Observer),
	}, report["key_sha256"])
	require.NoFileExists(t, os.Getenv("AKASHI_DB_PATH"))

	write("output", []byte("altered"))
	htmlReview(1)
	audit(1, false)
	runOffline(t, 1, append(append([]string{"prepare", "observation", "--at", secs(0), "--output", output, "--observation", observation}, base...), execution)...)
	write("output", []byte("staged"))
	p.Revoked = []uuid.UUID{plan.RequestID}
	doc("policy", p)
	audit(1, false)
	p.Revoked = nil
	doc("policy", p)
	wrong := plan
	wrong.DecisionID = uuid.New()
	doc("plan", wrong)
	audit(1, false)
	doc("plan", plan)
	write("observed", []byte("different"))
	audit(1, false)
	trail = sign(3, "observation", "--output", output, "--observation", observation, execution)
	require.Contains(t, string(audit(0, false)), `"observation_matches":false`)
	require.Contains(t, htmlReview(0), "Differs from the expected result")
	require.NotContains(t, htmlReview(0), `class="result match"`)
	audit(1, true)
	write("observed", obs)
	execution = sign(2, "execution", "--output", output, "--result", "failed", grant)
	trail = sign(3, "observation", "--output", output, "--observation", observation, execution)
	require.Contains(t, string(audit(0, false)), `"result":"failed"`)
	require.Contains(t, htmlReview(0), "<dd>failed</dd>")
	require.NotContains(t, htmlReview(0), `class="result match"`)
	audit(1, true)
}

func TestOfflineReceiptUsage(t *testing.T) {
	for _, args := range [][]string{{"prepare"}, {"attach", "approval"}, {"prepare", "execution", "--result", "unknown"}, {"review", "--format", "unknown"}, {"review", "--db", "local.db"}, {"prepare", "grant"}, {"attach", "request", "--at", "1", "--plan", "p", "--policy", "p", "--operation", "o", "--state", "s"}} {
		runOffline(t, 2, args...)
	}
	for _, args := range [][]string{{"prepare", "-h"}, {"attach", "execution", "-h"}, {"review", "-h"}} {
		require.Zero(t, dispatch(append([]string{"receipt"}, args...), io.Discard, io.Discard))
	}
}

func archiveInputs(t *testing.T, i byte) [8]string {
	t.Helper()
	dir := t.TempDir()
	write := func(name string, data []byte) string {
		path := filepath.Join(dir, name)
		require.NoError(t, os.WriteFile(path, data, 0600))
		return path
	}
	doc := func(name string, value any) string {
		b, err := json.Marshal(value)
		require.NoError(t, err)
		return write(name, b)
	}
	p := receipt.Policy{Scope: receipt.Scope{Project: "staging", AgentID: "builder", Action: "stage", Resource: "slot"}, MaxSeconds: 60}
	var keys [4]ed25519.PrivateKey
	for j, dst := range []*ed25519.PublicKey{&p.Requester, &p.Approver, &p.Executor, &p.Observer} {
		pub, key, err := ed25519.GenerateKey(rand.Reader)
		require.NoError(t, err)
		*dst, keys[j] = pub, key
	}
	op, state, output, obs := []byte{0, i}, []byte{1, i}, []byte{2, i}, []byte{3, i}
	plan := receipt.Plan{Scope: p.Scope, RolesSHA256: p.RolesDigest(), RequestID: uuid.New(), DecisionID: uuid.New(),
		ContentHash: "v2:" + receipt.Digest([]byte("decision")), OperationSHA256: receipt.Digest(op), StateSHA256: receipt.Digest(state), ExpectedObservationSHA256: receipt.Digest(obs)}
	intent, err := receipt.Request(plan, 100, keys[0])
	require.NoError(t, err)
	grant, err := receipt.Approve(intent, 110, 160, keys[1])
	require.NoError(t, err)
	exec, err := receipt.Record(grant, 120, "applied", receipt.Digest(output), keys[2])
	require.NoError(t, err)
	trail, err := receipt.Observe(exec, 130, receipt.Digest(obs), keys[3])
	require.NoError(t, err)
	return [8]string{
		doc("policy", p), doc("plan", plan), write("operation", op), write("state", state),
		write("expected", obs), write("output", output), write("observation", obs), doc("trail", trail),
	}
}

// Mix independently valid inputs from two archived operations. Neither a
// valid signature on another plan nor an identical filename is sufficient.
func TestArchivedReviewAllFileCombinations(t *testing.T) {
	paths := [2][8]string{archiveInputs(t, 0), archiveInputs(t, 1)}
	for mask := range 256 {
		for _, strict := range []bool{false, true} {
			args := []string{"review"}
			if strict {
				args = append(args, "--require-applied")
			}
			for j, flag := range []string{"policy", "plan", "operation", "state", "expected", "output", "observation"} {
				args = append(args, "--"+flag, paths[(mask>>j)&1][j])
			}
			want := 1
			if mask == 0 || mask == 255 {
				want = 0
			}
			runOffline(t, want, append(args, paths[mask>>7][7])...)
		}
	}
}

func TestPinnedInventoryAndStrictCoverage(t *testing.T) {
	dir := t.TempDir()
	files := archiveInputs(t, 0)
	line := func(path string) []byte {
		data, err := fs.ReadFile(os.DirFS(filepath.Dir(path)), filepath.Base(path))
		require.NoError(t, err)
		return append(data, '\n')
	}
	ledger, trail := line(files[1]), line(files[7])
	var v receipt.Trail
	require.NoError(t, json.Unmarshal(trail, &v))
	plans, records := filepath.Join(dir, "inventory"), filepath.Join(dir, "trails")
	require.NoError(t, os.WriteFile(plans, ledger, 0600))
	require.NoError(t, os.WriteFile(records, trail, 0600))
	args := []string{"coverage", "--policy", files[0], "--inventory", plans, "--trails", records, "--require-matched"}
	pin := append(append([]string{}, args...), "--inventory-sha256", receipt.Digest(ledger))
	result := runOffline(t, 0, pin...)
	require.Contains(t, string(result), receipt.Digest(ledger))
	require.Contains(t, string(result), receipt.Digest(trail))
	// Removing only a separator preserves JSON validity but changes the exact evidence.
	require.NoError(t, os.WriteFile(plans, bytes.TrimSpace(ledger), 0600))
	runOffline(t, 1, pin...)
	runOffline(t, 2, append(args, "--inventory-sha256=")...)
	runOffline(t, 2, append(args, "--inventory-sha256", "bad")...)
	require.NoError(t, os.WriteFile(plans, ledger, 0600))
	other := v
	other.Execution.Grant.Intent.Plan.RequestID = uuid.New()
	unmatched, err := json.Marshal(other)
	require.NoError(t, err)
	for reason, content := range map[string][]byte{"missing": nil, "unmatched_trails": append(bytes.Clone(trail), unmatched...), "duplicate_trail": append(bytes.Clone(trail), trail...)} {
		require.NoError(t, os.WriteFile(records, content, 0600))
		var out, diag bytes.Buffer
		require.Equal(t, 1, dispatch(append([]string{"receipt"}, pin...), &out, &diag))
		require.Contains(t, out.String(), `"`+reason+`":1`)
		require.Contains(t, diag.String(), "requires every operation")
		runOffline(t, 0, args[:len(args)-1]...)
	}
}

func TestArchivedReviewIdentifiesRegisteredKeyOwners(t *testing.T) {
	files := archiveInputs(t, 1)
	p, err := readReceipt[receipt.Policy](files[0])
	require.NoError(t, err)
	path := filepath.Join(t.TempDir(), "owners.csv")
	args := []string{"review", "--policy", files[0], "--plan", files[1], "--operation", files[2], "--state", files[3],
		"--expected", files[4], "--output", files[5], "--observation", files[6], "--key-owners", path}
	run := func(want int, rows string, format string) []byte {
		t.Helper()
		require.NoError(t, os.WriteFile(path, []byte(rows), 0600))
		return runOffline(t, want, append(args, "--format", format, files[7])...)
	}
	header := "key_sha256,owner\n"
	one, two := receipt.Digest(p.Observer)+",inspector\n", receipt.Digest(p.Requester)+",requester\n"
	three, four := receipt.Digest(p.Executor)+",<deploy>\n", receipt.Digest(p.Approver)+",reviewer\n"
	rows := header + one + two + three + four
	var report archivedReview
	require.NoError(t, json.Unmarshal(run(0, rows, "json"), &report))
	require.NotNil(t, report.KeyOwners)
	require.Equal(t, receipt.Digest([]byte(rows)), report.KeyOwners.RegisterSHA256)
	require.Equal(t, map[string]string{"requester": "requester", "approver": "reviewer", "executor": "<deploy>", "observer": "inspector"}, report.KeyOwners.ByRole)
	require.False(t, report.KeyOwners.SharedOwner)
	page := run(0, rows, "html")
	require.Contains(t, string(page), "&lt;deploy&gt;")
	require.NotContains(t, string(page), "<deploy>")
	same := header + one + two + three + receipt.Digest(p.Approver) + ",inspector\n"
	require.Contains(t, string(run(0, same, "json")), `"shared_owner":true`)
	require.Contains(t, string(run(0, same, "html")), "same owner for multiple roles")
	for _, bad := range []string{
		"", one + two + three + four, rows + four, header + one + two + three, header + one + two + three + one,
		header + one + two + three + receipt.Digest(nil) + ",other\n",
		header + one + two + three + receipt.Digest(p.Approver) + ",\n",
		header + one + two + three + receipt.Digest(p.Approver) + ",invalid\tname\n",
		string(bytes.Repeat([]byte{'x'}, 16385)),
	} {
		run(1, bad, "json")
	}
	runOffline(t, 2, append(args, "--key-owners", path, files[7])...)
}

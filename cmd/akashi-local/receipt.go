package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"time"

	"github.com/google/uuid"

	"github.com/ashita-ai/akashi/internal/integrity"
	"github.com/ashita-ai/akashi/internal/model"
	"github.com/ashita-ai/akashi/internal/storage/sqlite"
	"github.com/ashita-ai/akashi/receipt"
)

type receiptFiles struct {
	db, policy, operation, state, output, observation, expected string
	requireApplied                                              bool
	request, decision                                           uuid.UUID
}

func runReceipt(args []string, stdout, stderr io.Writer) int {
	var opts receiptFiles
	fs := flag.NewFlagSet("receipt", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {
		_, _ = fmt.Fprintln(stderr, `Usage: akashi-local receipt plan  [flags]
       akashi-local receipt check [flags] GRANT.json
       akashi-local receipt audit [flags] TRAIL.json
       akashi-local receipt prepare ROLE [flags] [PREVIOUS.json]
       akashi-local receipt attach ROLE [flags] --signature FILE [PREVIOUS.json]
       akashi-local receipt review [--format json|html] [flags] TRAIL.json
       akashi-local receipt coverage --policy FILE --inventory PLANS.jsonl --trails TRAILS.jsonl

For plan, check and audit supply --decision, --request, --policy, --operation and --state independently.
Audit also requires --output and --observation. These three read the current
decision. Prepare, attach and review use independent plan and policy files.
Roles are request, approval, execution and observation. Run each subcommand with -h.
No command executes an operation or consumes an approval.`)
		fs.PrintDefaults()
	}
	fs.StringVar(&opts.db, "db", "", "existing SQLite database")
	fs.StringVar(&opts.policy, "policy", "", "trusted operator policy file")
	fs.StringVar(&opts.operation, "operation", "", "exact operation file")
	fs.StringVar(&opts.state, "state", "", "precondition evidence file (fresh for check)")
	fs.StringVar(&opts.expected, "expected", "", "expected observation file pinned before approval (all modes)")
	fs.BoolVar(&opts.requireApplied, "require-applied", false, "require an applied report and the approved observation (audit with --expected)")
	fs.StringVar(&opts.output, "output", "", "execution evidence file (audit)")
	fs.StringVar(&opts.observation, "observation", "", "independent observation file (audit)")
	request := fs.String("request", "", "expected one-time request UUID")
	decision := fs.String("decision", "", "expected decision UUID")
	if len(args) == 0 {
		fs.Usage()
		return 2
	}
	mode := args[0]
	switch mode {
	case "-h", "--help", "help":
		fs.Usage()
		return 0
	case "prepare", "attach", "review":
		return runOfflineReceipt(mode, args[1:], stdout, stderr)
	case "coverage":
		return runCoverage(args[1:], stdout, stderr)
	case "plan", "check", "audit":
	default:
		fs.Usage()
		return 2
	}
	if err := fs.Parse(args[1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	req, errR := uuid.Parse(*request)
	dec, errD := uuid.Parse(*decision)
	if errR != nil || errD != nil || req == uuid.Nil || dec == uuid.Nil ||
		opts.policy == "" || opts.operation == "" || opts.state == "" ||
		(opts.requireApplied && (mode != "audit" || opts.expected == "")) ||
		(mode == "plan" && fs.NArg() != 0) || (mode != "plan" && fs.NArg() != 1) ||
		(mode == "audit" && (opts.output == "" || opts.observation == "")) ||
		(mode != "audit" && (opts.output != "" || opts.observation != "")) {
		fs.Usage()
		return 2
	}
	opts.request, opts.decision = req, dec
	result, err := opts.evaluate(mode, fs.Arg(0))
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "Receipt check failed:", err)
		return 1
	}
	if err := json.NewEncoder(stdout).Encode(result); err != nil {
		_, _ = fmt.Fprintln(stderr, "Cannot write receipt result.")
		return 1
	}
	return 0
}

// Avoid indefinite reads from a FIFO or device. Inputs and their paths
// must still come from a trusted directory controlled by the operator.
func openInput(path string) (*os.File, error) {
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() {
		return nil, errors.New("expected a regular file")
	}
	f, err := os.Open(path) //nolint:gosec // explicit local CLI input
	if err != nil {
		return nil, errors.New("cannot open input")
	}
	actual, err := f.Stat()
	if err != nil || !os.SameFile(info, actual) {
		_ = f.Close()
		return nil, errors.New("input changed during open")
	}
	return f, nil
}

func readReceipt[T receipt.Policy | receipt.Plan | receipt.Intent | receipt.Grant | receipt.Execution | receipt.Trail](path string) (T, error) {
	var zero T
	f, err := openInput(path)
	if err != nil {
		return zero, err
	}
	defer func() { _ = f.Close() }()
	return receipt.Decode[T](f)
}

func fileDigest(path string) (string, error) {
	f, err := openInput(path)
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	before, err := f.Stat()
	if err != nil || before.Size() == 0 {
		return "", errors.New("unreadable or empty evidence")
	}
	h := sha256.New()
	n, err := io.CopyN(h, f, before.Size())
	if err != nil || n != before.Size() {
		return "", errors.New("cannot read evidence")
	}
	after, err := f.Stat()
	if err != nil || after.Size() != n || !before.ModTime().Equal(after.ModTime()) {
		return "", errors.New("evidence changed during read")
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func (o receiptFiles) planInputs() (receipt.Plan, error) {
	var plan receipt.Plan
	op, err := fileDigest(o.operation)
	if err != nil {
		return plan, fmt.Errorf("operation: %w", err)
	}
	state, err := fileDigest(o.state)
	if err != nil {
		return plan, fmt.Errorf("state: %w", err)
	}
	if o.expected != "" {
		plan.ExpectedObservationSHA256, err = fileDigest(o.expected)
		if err != nil {
			return plan, fmt.Errorf("expected observation: %w", err)
		}
	}
	plan.OperationSHA256, plan.StateSHA256 = op, state
	return plan, nil
}

func (o receiptFiles) currentPlan(policy receipt.Policy, requestedAt int64) (receipt.Plan, error) {
	plan, err := o.planInputs()
	if err != nil {
		return plan, err
	}
	filename, err := resolveDBPath(o.db, "")
	if err != nil {
		return plan, errors.New("cannot locate database")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	db, err := sqlite.OpenReadOnly(ctx, filename, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		return plan, errors.New("cannot open local database read-only")
	}
	defer db.Close(ctx)
	rows, err := db.GetDecisionsByIDs(ctx, uuid.Nil, []uuid.UUID{o.decision})
	if err != nil {
		return plan, errors.New("cannot load decision")
	}
	d, ok := rows[o.decision]
	now := time.Now()
	if !ok || d.Project == nil || *d.Project != policy.Scope.Project || d.AgentID != policy.Scope.AgentID ||
		policy.Scope.OrgID != uuid.Nil || d.OrgID != uuid.Nil || d.Outcome == model.ErasedSentinel ||
		d.ValidFrom.IsZero() || d.ValidFrom.After(now) || d.ValidTo != nil ||
		d.TransactionTime.IsZero() || d.TransactionTime.After(now) {
		return plan, errors.New("current decision unavailable in policy scope")
	}
	// Timestamps on receipts have whole-second resolution. A signed request
	// cannot already refer to a decision that did not exist at that time.
	if requestedAt != 0 && (requestedAt < d.ValidFrom.Unix() || requestedAt < d.TransactionTime.Unix()) {
		return plan, errors.New("request predates the current decision")
	}
	// Require a direct v2 match. A migration explanation alone cannot
	// bind a signature to the decision type visible to the operator.
	hash := integrity.ComputeContentHash(d.ID, d.DecisionType, d.Outcome, d.Confidence, d.Reasoning, d.ValidFrom)
	if hash != d.ContentHash {
		return plan, errors.New("decision lacks a matching v2 content hash")
	}
	plan.Scope, plan.RequestID, plan.DecisionID, plan.ContentHash = policy.Scope, o.request, d.ID, hash
	plan.RolesSHA256 = policy.RolesDigest()
	return plan, policy.ValidatePlan(plan)
}

func (o receiptFiles) evaluate(mode, path string) (any, error) {
	policy, err := readReceipt[receipt.Policy](o.policy)
	if err != nil {
		return nil, fmt.Errorf("policy: %w", err)
	}
	var grant receipt.Grant
	var trail receipt.Trail
	switch mode {
	case "check":
		grant, err = readReceipt[receipt.Grant](path)
	case "audit":
		trail, err = readReceipt[receipt.Trail](path)
		grant = trail.Execution.Grant
	}
	if err != nil {
		return nil, err
	}
	plan, err := o.currentPlan(policy, grant.Intent.RequestedAt)
	if err != nil {
		return nil, err
	}
	switch mode {
	case "plan":
		return plan, nil
	case "check":
		if err := receipt.Check(policy, plan, grant, time.Now()); err != nil {
			return nil, err
		}
		return map[string]any{"status": "grant_matches", "plan": plan, "expires_at": grant.ExpiresAt}, nil
	case "audit":
		return o.verifyTrail(policy, plan, trail)
	default:
		return nil, errors.New("unknown receipt mode")
	}
}

type auditReport struct {
	Status             string       `json:"status"`
	Plan               receipt.Plan `json:"plan"`
	Result             string       `json:"result"`
	ExecutedAt         int64        `json:"executed_at"`
	ObservedAt         int64        `json:"observed_at"`
	ObservationMatches *bool        `json:"observation_matches,omitempty"`
}

func (o receiptFiles) verifyTrail(policy receipt.Policy, plan receipt.Plan, trail receipt.Trail) (*auditReport, error) {
	verify := receipt.Audit
	if o.requireApplied {
		verify = receipt.RequireApplied
	}
	if err := verify(policy, plan, trail, time.Now()); err != nil {
		return nil, err
	}
	output, err := fileDigest(o.output)
	if err != nil || output != trail.Execution.OutputSHA256 {
		return nil, errors.New("execution evidence missing or changed")
	}
	observed, err := fileDigest(o.observation)
	if err != nil || observed != trail.ObservationSHA256 {
		return nil, errors.New("observation evidence missing or changed")
	}
	result := &auditReport{Status: "trail_verified", Plan: plan, Result: trail.Execution.Result,
		ExecutedAt: trail.Execution.ExecutedAt, ObservedAt: trail.ObservedAt}
	if plan.ExpectedObservationSHA256 != "" {
		matches := observed == plan.ExpectedObservationSHA256
		result.ObservationMatches = &matches
	}
	return result, nil
}

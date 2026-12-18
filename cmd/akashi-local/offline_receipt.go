package main

import (
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"time"

	"github.com/ashita-ai/akashi/receipt"
)

type offlineReceipt struct {
	receiptFiles
	planFile, signature, role, result, format, keyOwners string
	at, expires                                          int64
}

func runOfflineReceipt(mode string, args []string, stdout, stderr io.Writer) int {
	var o offlineReceipt
	fs := flag.NewFlagSet(mode, flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {
		_, _ = fmt.Fprintln(stderr, `Usage: akashi-local receipt prepare ROLE [flags] [PREVIOUS.json]
       akashi-local receipt attach ROLE [flags] --signature FILE [PREVIOUS.json]
       akashi-local receipt review [--format json|html] [flags] TRAIL.json

Supply independent --plan, --policy, --operation, --state and any pinned --expected.
For prepare and attach use identical flags, including --at UNIX_SECONDS.
  request       No previous document
  approval      REQUEST.json --expires-at UNIX_SECONDS
  execution     GRANT.json --result applied|failed --output FILE
  observation   EXECUTION.json --output FILE --observation FILE

Prepare emits the exact bytes to sign. Attach verifies a detached Ed25519 signature.
Review requires --output FILE and --observation FILE. These offline commands
do not read a current decision, authorize a new attempt or consume a grant.`)
		fs.PrintDefaults()
	}
	if mode != "review" {
		if len(args) == 0 {
			fs.Usage()
			return 2
		}
		o.role, args = args[0], args[1:]
		switch o.role {
		case "-h", "--help", "help":
			fs.Usage()
			return 0
		case "request", "approval", "execution", "observation":
		default:
			fs.Usage()
			return 2
		}
		fs.Int64Var(&o.at, "at", 0, "signer's reported event time in Unix seconds")
	}
	fs.StringVar(&o.planFile, "plan", "", "independently retained plan")
	fs.StringVar(&o.policy, "policy", "", "trusted policy snapshot")
	fs.StringVar(&o.operation, "operation", "", "exact operation file")
	fs.StringVar(&o.state, "state", "", "approved precondition snapshot")
	fs.StringVar(&o.expected, "expected", "", "expected observation if pinned in the plan")
	if mode == "attach" {
		fs.StringVar(&o.signature, "signature", "", "raw 64-byte signature")
	}
	if o.role == "approval" {
		fs.Int64Var(&o.expires, "expires-at", 0, "exclusive expiry in Unix seconds")
	}
	if o.role == "execution" {
		fs.StringVar(&o.result, "result", "", "applied or failed")
	}
	needObservation := mode == "review" || o.role == "observation"
	needOutput := needObservation || o.role == "execution"
	if needOutput {
		fs.StringVar(&o.output, "output", "", "execution evidence")
	}
	if needObservation {
		fs.StringVar(&o.observation, "observation", "", "observed evidence")
	}
	if mode == "review" {
		fs.Func("key-owners", "operator-supplied key owner register for this policy (CSV)", func(path string) error {
			if path == "" || o.keyOwners != "" {
				return errors.New("supply one key owner register")
			}
			o.keyOwners = path
			return nil
		})
		fs.StringVar(&o.format, "format", "json", "review format (json or html)")
		fs.BoolVar(&o.requireApplied, "require-applied", false, "require applied and a matching pinned observation")
	}
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	wantArgs := 1
	if o.role == "request" {
		wantArgs = 0
	}
	if (mode == "review" && o.format != "json" && o.format != "html") || fs.NArg() != wantArgs || o.planFile == "" || o.policy == "" || o.operation == "" || o.state == "" ||
		(mode != "review" && o.at <= 0) || (mode == "attach" && o.signature == "") ||
		(o.role == "approval" && o.expires <= 0) || (o.role == "execution" && o.result != "applied" && o.result != "failed") ||
		(needOutput && o.output == "") || (needObservation && o.observation == "") || (o.requireApplied && o.expected == "") {
		fs.Usage()
		return 2
	}
	data, err := o.process(fs.Arg(0))
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "Receipt verification failed:", err)
		return 1
	}
	if n, err := stdout.Write(data); err != nil || n != len(data) {
		_, _ = fmt.Fprintln(stderr, "Cannot write receipt result.")
		return 1
	}
	return 0
}

func (o offlineReceipt) process(path string) ([]byte, error) {
	p, err := readReceipt[receipt.Policy](o.policy)
	if err != nil {
		return nil, fmt.Errorf("policy: %w", err)
	}
	plan, err := readReceipt[receipt.Plan](o.planFile)
	if err != nil {
		return nil, fmt.Errorf("plan: %w", err)
	}
	if err := p.ValidatePlan(plan); err != nil {
		return nil, err
	}
	inputs, err := o.planInputs()
	if err != nil {
		return nil, err
	}
	if inputs.OperationSHA256 != plan.OperationSHA256 || inputs.StateSHA256 != plan.StateSHA256 ||
		inputs.ExpectedObservationSHA256 != plan.ExpectedObservationSHA256 {
		return nil, errors.New("operation, state or expectation differs from plan")
	}
	switch o.role {
	case "request":
		return finishStatement(p, plan, receipt.Intent{Plan: plan, RequestedAt: o.at}, o.signature)
	case "approval":
		i, err := readReceipt[receipt.Intent](path)
		if err != nil {
			return nil, err
		}
		return finishStatement(p, plan, receipt.Grant{Intent: i, ApprovedAt: o.at, ExpiresAt: o.expires}, o.signature)
	case "execution":
		g, err := readReceipt[receipt.Grant](path)
		if err != nil {
			return nil, err
		}
		h, err := fileDigest(o.output)
		if err != nil {
			return nil, fmt.Errorf("output: %w", err)
		}
		return finishStatement(p, plan, receipt.Execution{Grant: g, ExecutedAt: o.at, Result: o.result, OutputSHA256: h}, o.signature)
	case "observation":
		e, err := readReceipt[receipt.Execution](path)
		if err != nil {
			return nil, err
		}
		if h, err := fileDigest(o.output); err != nil || h != e.OutputSHA256 {
			return nil, errors.New("execution evidence missing or changed")
		}
		h, err := fileDigest(o.observation)
		if err != nil {
			return nil, fmt.Errorf("observation: %w", err)
		}
		return finishStatement(p, plan, receipt.Trail{Execution: e, ObservedAt: o.at, ObservationSHA256: h}, o.signature)
	default:
		v, err := readReceipt[receipt.Trail](path)
		if err != nil {
			return nil, err
		}
		report, err := o.verifyTrail(p, plan, v)
		if err != nil {
			return nil, err
		}
		g := v.Execution.Grant
		report.Status = "archived_trail_verified"
		review := archivedReview{
			auditReport: *report,
			RequestedAt: g.Intent.RequestedAt, ApprovedAt: g.ApprovedAt, ExpiresAt: g.ExpiresAt,
			OutputSHA256: v.Execution.OutputSHA256, ObservationSHA256: v.ObservationSHA256,
			KeySHA256: map[string]string{
				"requester": receipt.Digest(p.Requester), "approver": receipt.Digest(p.Approver),
				"executor": receipt.Digest(p.Executor), "observer": receipt.Digest(p.Observer),
			},
		}
		if o.keyOwners != "" {
			review.KeyOwners, err = readKeyOwners(o.keyOwners, review.KeySHA256)
			if err != nil {
				return nil, err
			}
		}
		if o.format == "html" {
			return review.renderHTML()
		}
		return documentBytes(review)
	}
}

func documentBytes(v any) ([]byte, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	return append(b, '\n'), nil
}

// Never execute an external signer. Rebuild the exact message from the
// independently supplied inputs on both invocations.
func finishStatement[T receipt.Intent | receipt.Grant | receipt.Execution | receipt.Trail](p receipt.Policy, plan receipt.Plan, draft T, signature string) ([]byte, error) {
	if signature == "" {
		return receipt.SigningBytes(p, plan, draft, time.Now())
	}
	f, err := openInput(signature)
	if err != nil {
		return nil, fmt.Errorf("signature: %w", err)
	}
	defer func() { _ = f.Close() }()
	sig, err := io.ReadAll(io.LimitReader(f, ed25519.SignatureSize+1))
	if err != nil || len(sig) != ed25519.SignatureSize {
		return nil, errors.New("invalid detached signature")
	}
	switch v := any(&draft).(type) {
	case *receipt.Intent:
		v.Signature = sig
		err = receipt.VerifyRequest(p, plan, *v, time.Now())
	case *receipt.Grant:
		v.Signature = sig
		err = receipt.Check(p, plan, *v, time.Now())
	case *receipt.Execution:
		v.Signature = sig
		err = receipt.VerifyExecution(p, plan, *v, time.Now())
	case *receipt.Trail:
		v.Signature = sig
		err = receipt.Audit(p, plan, *v, time.Now())
	default:
		return nil, errors.New("unsupported statement")
	}
	if err != nil {
		return nil, err
	}
	return documentBytes(draft)
}

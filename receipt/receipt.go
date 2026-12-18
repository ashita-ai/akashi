// Package receipt links an Akashi decision to a signed request, approval,
// execution statement and observation. Callers supply their own trusted
// policy and expected plan. Never derive either from the submitted proof.
//
// Check is a point-in-time comparison. The executor still owns atomic state
// checks and one-time consumption of the request ID. Audit authenticates the
// statements, including reports of failed attempts. It cannot establish the
// truth of a statement or issue permission for another attempt.
package receipt

import (
	"bytes"
	"crypto"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/google/uuid"
)

// Scope is an exact match. OrgID is the zero UUID for self-contained Akashi.
type Scope struct {
	OrgID    uuid.UUID `json:"org_id"`
	Project  string    `json:"project"`
	AgentID  string    `json:"agent_id"`
	Action   string    `json:"action"`
	Resource string    `json:"resource"`
}

// Policy must be provisioned independently of the submitter. Key custody
// and the mapping from keys to principals belong to the operator.
type Policy struct {
	Scope      Scope             `json:"scope"`
	Requester  ed25519.PublicKey `json:"requester"`
	Approver   ed25519.PublicKey `json:"approver"`
	Executor   ed25519.PublicKey `json:"executor"`
	Observer   ed25519.PublicKey `json:"observer"`
	MaxSeconds int64             `json:"max_seconds"`
	Revoked    []uuid.UUID       `json:"revoked,omitempty"`
}

// Plan identifies one attempt. StateSHA256 binds the exact evidence
// snapshot on which the grant depends, e.g. a schema version and row IDs.
type Plan struct {
	Scope           Scope     `json:"scope"`
	RequestID       uuid.UUID `json:"request_id"`
	DecisionID      uuid.UUID `json:"decision_id"`
	ContentHash     string    `json:"content_hash"`
	RolesSHA256     string    `json:"roles_sha256"`
	OperationSHA256 string    `json:"operation_sha256"`
	StateSHA256     string    `json:"state_sha256"`
	// For deterministic effects, pin the expected observation before approval.
	ExpectedObservationSHA256 string `json:"expected_observation_sha256,omitempty"`
}

// Times in all four statements are Unix seconds as reported by the signer.
type Intent struct {
	Plan        Plan   `json:"plan"`
	RequestedAt int64  `json:"requested_at"`
	Signature   []byte `json:"signature,omitempty"`
}

// Grant covers a half-open interval [ApprovedAt, ExpiresAt).
type Grant struct {
	Intent     Intent `json:"intent"`
	ApprovedAt int64  `json:"approved_at"`
	ExpiresAt  int64  `json:"expires_at"`
	Signature  []byte `json:"signature,omitempty"`
}

// Execution binds a result (applied or failed) and its evidence to a grant.
type Execution struct {
	Grant        Grant  `json:"grant"`
	ExecutedAt   int64  `json:"executed_at"`
	Result       string `json:"result"`
	OutputSHA256 string `json:"output_sha256"`
	Signature    []byte `json:"signature,omitempty"`
}

// Trail includes an independent observer's digest of the observed state.
type Trail struct {
	Execution         Execution `json:"execution"`
	ObservedAt        int64     `json:"observed_at"`
	ObservationSHA256 string    `json:"observation_sha256"`
	Signature         []byte    `json:"signature,omitempty"`
}

// Digest returns a lowercase SHA-256 hex digest of the exact bytes.
func Digest(data []byte) string {
	h := sha256.Sum256(data)
	return hex.EncodeToString(h[:])
}

func validDigest(s string) bool {
	if len(s) != 2*sha256.Size || s != strings.ToLower(s) {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil
}

func (p Plan) validate() error {
	for _, s := range []string{p.Scope.Project, p.Scope.AgentID, p.Scope.Action, p.Scope.Resource} {
		if s == "" || s == "*" || len(s) > 1024 || strings.TrimSpace(s) != s || !utf8.ValidString(s) ||
			strings.IndexFunc(s, func(r rune) bool { return !unicode.IsPrint(r) }) >= 0 {
			return errors.New("missing or invalid action scope")
		}
	}
	if p.RequestID == uuid.Nil || p.DecisionID == uuid.Nil {
		return errors.New("missing request or decision ID")
	}
	hash, ok := strings.CutPrefix(p.ContentHash, "v2:")
	if p.ExpectedObservationSHA256 != "" && !validDigest(p.ExpectedObservationSHA256) {
		return errors.New("invalid expected observation digest")
	}
	if !ok || !validDigest(hash) || !validDigest(p.RolesSHA256) || !validDigest(p.OperationSHA256) || !validDigest(p.StateSHA256) {
		return errors.New("invalid decision, operation or state digest")
	}
	return nil
}

// Each signature includes the full preceding signed message. The caller
// clears only the outer signature. Keep the v1 JSON field order stable.
func message(role string, v any) ([]byte, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	return append([]byte("akashi/action/v1/"+role+"\n"), b...), nil
}

func sign(key crypto.Signer, role string, v any) ([]byte, error) {
	if key == nil {
		return nil, errors.New("missing signer")
	}
	if raw, ok := key.(ed25519.PrivateKey); ok && len(raw) != ed25519.PrivateKeySize {
		return nil, errors.New("invalid private key length")
	}
	pub, ok := key.Public().(ed25519.PublicKey)
	if !ok || len(pub) != ed25519.PublicKeySize {
		return nil, errors.New("expected Ed25519 signer")
	}
	data, err := message(role, v)
	if err != nil {
		return nil, err
	}
	sig, err := key.Sign(rand.Reader, data, crypto.Hash(0))
	if err != nil {
		return nil, err
	}
	if !ed25519.Verify(pub, data, sig) {
		return nil, errors.New("signer returned an invalid signature")
	}
	return sig, nil
}

func verify(key ed25519.PublicKey, role string, v any, sig []byte) error {
	data, err := message(role, v)
	if err != nil {
		return err
	}
	if len(key) != ed25519.PublicKeySize || !ed25519.Verify(key, data, sig) {
		return fmt.Errorf("invalid %s signature", role)
	}
	return nil
}

// Request signs the exact plan after the requester has inspected it.
func Request(plan Plan, at int64, key crypto.Signer) (Intent, error) {
	if err := plan.validate(); err != nil {
		return Intent{}, err
	}
	if at <= 0 {
		return Intent{}, errors.New("invalid request time")
	}
	v := Intent{Plan: plan, RequestedAt: at}
	sig, err := sign(key, "request", v)
	v.Signature = sig
	return v, err
}

// Approve signs a request. The approver is responsible for verifying
// the request and deciding whether to grant it.
func Approve(i Intent, at, until int64, key crypto.Signer) (Grant, error) {
	v := Grant{Intent: i, ApprovedAt: at, ExpiresAt: until}
	if err := v.validate(); err != nil {
		return Grant{}, err
	}
	sig, err := sign(key, "approval", v)
	v.Signature = sig
	return v, err
}

func (v Grant) validate() error {
	if err := v.Intent.Plan.validate(); err != nil {
		return err
	}
	if len(v.Intent.Signature) != ed25519.SignatureSize || v.Intent.RequestedAt <= 0 || v.ApprovedAt < v.Intent.RequestedAt || v.ExpiresAt <= v.ApprovedAt {
		return errors.New("incomplete request or invalid approval interval")
	}
	return nil
}

// Record signs the executor's statement about an attempt, including failures.
func Record(g Grant, at int64, result, outputSHA256 string, key crypto.Signer) (Execution, error) {
	v := Execution{Grant: g, ExecutedAt: at, Result: result, OutputSHA256: outputSHA256}
	if err := v.validate(); err != nil {
		return Execution{}, err
	}
	sig, err := sign(key, "execution", v)
	v.Signature = sig
	return v, err
}

func (v Execution) validate() error {
	if len(v.Grant.Signature) != ed25519.SignatureSize || v.ExecutedAt <= 0 ||
		(v.Result != "applied" && v.Result != "failed") || !validDigest(v.OutputSHA256) {
		return errors.New("incomplete execution statement")
	}
	return nil
}

// Observe signs evidence collected by the observer after execution.
func Observe(e Execution, at int64, digest string, key crypto.Signer) (Trail, error) {
	if err := e.validate(); err != nil {
		return Trail{}, err
	}
	if len(e.Signature) != ed25519.SignatureSize || at < e.ExecutedAt || !validDigest(digest) {
		return Trail{}, errors.New("incomplete observation or invalid time")
	}
	v := Trail{Execution: e, ObservedAt: at, ObservationSHA256: digest}
	sig, err := sign(key, "observation", v)
	v.Signature = sig
	return v, err
}

// RolesDigest binds each role to its key, in order. An approval for one
// executor must not transfer to a replacement after a policy change.
func (p Policy) RolesDigest() string {
	data := []byte("akashi/action/v1/roles\n")
	for _, k := range []ed25519.PublicKey{p.Requester, p.Approver, p.Executor, p.Observer} {
		data = append(data, k...)
	}
	return Digest(data)
}

func (p Policy) validateKeysAndLifetime() error {
	if p.MaxSeconds <= 0 {
		return errors.New("policy requires a positive maximum lifetime")
	}
	keys := []ed25519.PublicKey{p.Requester, p.Approver, p.Executor, p.Observer}
	for i, key := range keys {
		if len(key) != ed25519.PublicKeySize || bytes.Equal(key, make([]byte, ed25519.PublicKeySize)) {
			return errors.New("policy requires four Ed25519 public keys")
		}
		for _, prev := range keys[:i] {
			if bytes.Equal(key, prev) {
				return errors.New("policy reuses a role key")
			}
		}
	}
	return nil
}

// ValidatePlan checks a proposed plan against the current operator policy.
func (p Policy) ValidatePlan(plan Plan) error {
	if err := plan.validate(); err != nil {
		return err
	}
	if err := p.validateKeysAndLifetime(); err != nil {
		return err
	}
	if plan.RolesSHA256 != p.RolesDigest() {
		return errors.New("role keys changed")
	}
	if p.Scope != plan.Scope {
		return errors.New("action outside policy scope")
	}
	if slices.Contains(p.Revoked, plan.RequestID) {
		return errors.New("request revoked by policy")
	}
	return nil
}

// VerifyRequest checks the requester signature and independently supplied
// expectations before an approver considers the action.
func VerifyRequest(p Policy, expected Plan, i Intent, now time.Time) error {
	if err := i.checkUnsigned(p, expected, now); err != nil {
		return err
	}
	sig := i.Signature
	i.Signature = nil
	return verify(p.Requester, "request", i, sig)
}

func (i Intent) checkUnsigned(p Policy, expected Plan, now time.Time) error {
	if err := p.ValidatePlan(expected); err != nil {
		return err
	}
	if i.Plan != expected {
		return errors.New("request differs from the expected plan")
	}
	if i.RequestedAt <= 0 || i.RequestedAt > now.Unix() {
		return errors.New("invalid request time")
	}
	return nil
}

// Check verifies the grant at now. It neither executes nor consumes it.
func Check(p Policy, expected Plan, g Grant, now time.Time) error {
	if err := g.checkUnsigned(p, expected, now); err != nil {
		return err
	}
	sig := g.Signature
	g.Signature = nil
	return verify(p.Approver, "approval", g, sig)
}

func (g Grant) checkUnsigned(p Policy, expected Plan, now time.Time) error {
	if err := VerifyRequest(p, expected, g.Intent, now); err != nil {
		return err
	}
	if err := g.validate(); err != nil {
		return err
	}
	if g.ExpiresAt-g.ApprovedAt > p.MaxSeconds {
		return errors.New("approval exceeds maximum lifetime")
	}
	if now.Unix() < g.ApprovedAt || now.Unix() >= g.ExpiresAt {
		return errors.New("outside approval interval")
	}
	return nil
}

// VerifyExecution lets an observer authenticate an executor's signed report
// before recording a separate observation. Verify the actual evidence bytes
// against OutputSHA256 when available.
func VerifyExecution(p Policy, expected Plan, e Execution, now time.Time) error {
	if err := e.checkUnsigned(p, expected, now); err != nil {
		return err
	}
	sig := e.Signature
	e.Signature = nil
	return verify(p.Executor, "execution", e, sig)
}

func (e Execution) checkUnsigned(p Policy, expected Plan, now time.Time) error {
	if err := Check(p, expected, e.Grant, time.Unix(e.ExecutedAt, 0)); err != nil {
		return err
	}
	if err := e.validate(); err != nil {
		return err
	}
	if e.ExecutedAt > now.Unix() {
		return errors.New("execution is in the future")
	}
	return nil
}

// Audit verifies a trail under the supplied policy at the reported execution
// time. Inspect Execution.Result separately. Use a trusted policy snapshot
// for historical audits when keys or revocations have since changed.
func Audit(p Policy, expected Plan, v Trail, now time.Time) error {
	if err := v.checkUnsigned(p, expected, now); err != nil {
		return err
	}
	sig := v.Signature
	v.Signature = nil
	return verify(p.Observer, "observation", v, sig)
}

func (v Trail) checkUnsigned(p Policy, expected Plan, now time.Time) error {
	if err := VerifyExecution(p, expected, v.Execution, now); err != nil {
		return err
	}
	if v.ObservedAt < v.Execution.ExecutedAt || v.ObservedAt > now.Unix() || !validDigest(v.ObservationSHA256) {
		return errors.New("invalid observation time or digest")
	}
	return nil
}

// RequireApplied checks a complete trail and the precommitted result.
// An authenticated failure remains auditable through Audit. The caller
// must also check evidence bytes when relying on externally held files.
func RequireApplied(p Policy, expected Plan, v Trail, now time.Time) error {
	if err := Audit(p, expected, v, now); err != nil {
		return err
	}
	if expected.ExpectedObservationSHA256 == "" {
		return errors.New("plan has no expected observation")
	}
	if v.Execution.Result != "applied" {
		return errors.New("executor reported failure")
	}
	if v.ObservationSHA256 != expected.ExpectedObservationSHA256 {
		return errors.New("observed effect differs from approval")
	}
	return nil
}

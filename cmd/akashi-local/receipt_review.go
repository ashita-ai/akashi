package main

import (
	"bytes"
	_ "embed"
	"encoding/csv"
	"errors"
	"html/template"
	"io"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/ashita-ai/akashi/receipt"
)

// Owner names are an external assertion by the register provider. Keep
// them out of the signed documents and surface reused names explicitly.
type keyOwners struct {
	RegisterSHA256 string            `json:"register_sha256"`
	ByRole         map[string]string `json:"by_role"`
	SharedOwner    bool              `json:"shared_owner"`
}

func readKeyOwners(path string, fingerprints map[string]string) (*keyOwners, error) {
	f, err := openInput(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	const maxSize = 16 << 10
	data, err := io.ReadAll(io.LimitReader(f, maxSize+1))
	if err != nil || len(data) > maxSize || !utf8.Valid(data) {
		return nil, errors.New("unreadable or oversized key owner register")
	}
	reader := csv.NewReader(bytes.NewReader(data))
	reader.FieldsPerRecord = 2
	rows, err := reader.ReadAll()
	if err != nil || len(rows) != len(fingerprints)+1 || rows[0][0] != "key_sha256" || rows[0][1] != "owner" {
		return nil, errors.New("expected header key_sha256,owner and exactly four key owner records")
	}
	byKey := make(map[string]string)
	for _, row := range rows[1:] {
		key, id := row[0], row[1]
		if byKey[key] != "" || id == "" || strings.TrimSpace(id) != id || len(id) > 256 ||
			strings.IndexFunc(id, func(r rune) bool { return !unicode.IsPrint(r) }) >= 0 {
			return nil, errors.New("duplicate key or invalid owner ID")
		}
		byKey[key] = id
	}
	result := &keyOwners{RegisterSHA256: receipt.Digest(data), ByRole: make(map[string]string)}
	seen := make(map[string]bool)
	for role, key := range fingerprints {
		id := byKey[key]
		if id == "" {
			return nil, errors.New("key owner register does not match this policy")
		}
		result.ByRole[role] = id
		result.SharedOwner = result.SharedOwner || seen[id]
		seen[id] = true
	}
	return result, nil
}

type archivedReview struct {
	KeyOwners *keyOwners `json:"key_owners,omitempty"`
	auditReport
	CurrentDecisionChecked bool              `json:"current_decision_checked"`
	RequestedAt            int64             `json:"requested_at"`
	ApprovedAt             int64             `json:"approved_at"`
	ExpiresAt              int64             `json:"expires_at"`
	OutputSHA256           string            `json:"output_sha256"`
	ObservationSHA256      string            `json:"observation_sha256"`
	KeySHA256              map[string]string `json:"key_sha256"`
}

//go:embed receipt_review.html
var reviewHTML string

func (r archivedReview) Observation() string {
	switch {
	case r.ObservationMatches == nil:
		return "No expectation recorded"
	case *r.ObservationMatches:
		return "Matches the expected result"
	default:
		return "Differs from the expected result"
	}
}

func (r archivedReview) Matched() bool {
	return r.Result == "applied" && r.ObservationMatches != nil && *r.ObservationMatches
}

func (r archivedReview) renderHTML() ([]byte, error) {
	t, err := template.New("receipt").Funcs(template.FuncMap{
		"utc": func(seconds int64) string { return time.Unix(seconds, 0).UTC().Format("2006-01-02 15:04:05") },
	}).Parse(reviewHTML)
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	if err := t.Execute(&buf, r); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/ashita-ai/akashi/internal/conflicts"
)

// readCandidateAuditJSONL parses candidate-pair-keyed audit observations from
// a local JSONL file. Blank lines are skipped.
func readCandidateAuditJSONL(r io.Reader) ([]conflicts.CandidateAuditObservation, error) {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	var out []conflicts.CandidateAuditObservation
	lineNum := 0
	for scanner.Scan() {
		lineNum++
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var obs conflicts.CandidateAuditObservation
		if err := json.Unmarshal([]byte(line), &obs); err != nil {
			return nil, fmt.Errorf("candidate audit jsonl line %d: %w", lineNum, err)
		}
		out = append(out, obs)
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("candidate audit jsonl: %w", err)
	}
	return out, nil
}

// runCandidateAuditMode runs candidate-level IPW recall + Wilson CI precision
// evaluation with three-way split enforcement (dev / validation / locked-blind),
// either from a local JSONL file (--pairs) or directly from Postgres
// (AKASHI_DB_DSN, joining conflict_gold_labels and suppressed_pair_samples).
func runCandidateAuditMode(ctx context.Context, pairsPath string, split conflicts.GoldSplit, releaseCandidate bool, suppressionRate float64, save bool) int {
	if err := conflicts.ValidateSplitAccess(split, releaseCandidate); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}

	var (
		obs []conflicts.CandidateAuditObservation
		err error
	)
	if pairsPath != "" {
		f, openErr := os.Open(pairsPath) // #nosec G304 -- operator-supplied local file path
		if openErr != nil {
			fmt.Fprintf(os.Stderr, "open --pairs %q: %v\n", pairsPath, openErr)
			return 1
		}
		obs, err = readCandidateAuditJSONL(f)
		_ = f.Close()
		if err != nil {
			fmt.Fprintf(os.Stderr, "read --pairs %q: %v\n", pairsPath, err)
			return 1
		}
	} else {
		dsn := os.Getenv("AKASHI_DB_DSN")
		if dsn == "" {
			fmt.Fprintln(os.Stderr, "audit mode requires --pairs PATH or AKASHI_DB_DSN")
			return 1
		}
		orgID := os.Getenv("AKASHI_ORG_ID")
		if orgID == "" {
			orgID = "00000000-0000-0000-0000-000000000000"
		}
		pool, poolErr := pgxpool.New(ctx, dsn)
		if poolErr != nil {
			fmt.Fprintln(os.Stderr, "open db:", poolErr)
			return 1
		}
		defer pool.Close()

		obs, err = conflicts.LoadCandidateAuditObservations(ctx, pool, orgID, suppressionRate)
		if err != nil {
			fmt.Fprintln(os.Stderr, "load candidate audit observations:", err)
			return 1
		}
	}

	report, err := conflicts.EvaluateCandidateAudit(obs, conflicts.CandidateAuditOptions{
		Split:            split,
		ReleaseCandidate: releaseCandidate,
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, "candidate audit failed:", err)
		return 1
	}
	if report.TotalObservations == 0 {
		fmt.Fprintf(os.Stderr, "no candidate audit observations found for split=%s\n", split)
		return 1
	}

	fmt.Print(conflicts.FormatCandidateAuditReport(report))
	if save {
		if err := saveResults("audit", report); err != nil {
			fmt.Fprintln(os.Stderr, "save:", err)
			return 1
		}
	}
	return 0
}

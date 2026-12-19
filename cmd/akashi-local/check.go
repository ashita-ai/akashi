package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"time"
	"unicode"

	"github.com/google/uuid"

	"github.com/ashita-ai/akashi/internal/compact"
	"github.com/ashita-ai/akashi/internal/model"
	"github.com/ashita-ai/akashi/internal/service/decisions"
	"github.com/ashita-ai/akashi/internal/storage/sqlite"
)

func runCheck(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("check", flag.ContinueOnError)
	fs.SetOutput(stderr)
	path := fs.String("db", "", "existing SQLite file (defaults to AKASHI_DB_PATH or ~/.akashi/local.db)")
	resume := fs.Bool("resume", false, "fill unused slots with recent activity in this project")
	asJSON := fs.Bool("json", false, "print the concise akashi_check reply, including review details")
	fs.Usage = func() {
		_, _ = fmt.Fprintln(stderr, "Usage: akashi-local check [flags] PROJECT QUESTION\n       akashi-local check [--db PATH] [--json] DECISION_ID\nQuote a multi-word question or pass - to read a line from stdin.")
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	project, question := strings.TrimSpace(fs.Arg(0)), strings.TrimSpace(fs.Arg(1))
	if fs.NArg() == 1 && !*resume && len(project) == 36 && uuid.Validate(project) == nil {
		question, project = project, ""
	} else if fs.NArg() != 2 || project == "" || project == "*" || question == "" {
		fs.Usage()
		return 2
	}
	if question == "-" {
		scan := bufio.NewScanner(stdin)
		if !scan.Scan() || strings.TrimSpace(scan.Text()) == "" {
			_, _ = fmt.Fprintln(stderr, "Expected one nonempty line on stdin.")
			return 2
		}
		question = strings.TrimSpace(scan.Text())
	}
	filename, err := resolveDBPath(*path, "")
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "Cannot locate the database. Supply --db.")
		return 1
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	db, err := sqlite.OpenReadOnly(ctx, filename, logger)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "Cannot read that Akashi database. Check the path and schema with akashi-local doctor.")
		return 1
	}
	defer db.Close(ctx)
	svc := localService(db, logger)
	resp, err := svc.Check(ctx, uuid.Nil, decisions.CheckInput{Project: project, Query: question, Resume: *resume})
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "Check failed. Retry when edits have settled or run akashi-local doctor.")
		return 1
	}
	svc.EnrichCheck(ctx, uuid.Nil, &resp, nil)
	result := compact.CheckResult(resp, true)
	if *asJSON {
		err = json.NewEncoder(stdout).Encode(result)
	} else {
		if project == "" {
			project = "Decision lookup"
			if len(resp.Decisions) == 1 && resp.Decisions[0].Project != nil {
				project = *resp.Decisions[0].Project
			}
		}
		_, err = io.WriteString(stdout, checkText(project, result))
	}
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "Cannot write check results.")
		return 1
	}
	return 0
}

// Saved outcomes and agent names are untrusted terminal text.
func terminalText(v any) string {
	parts := strings.FieldsFunc(fmt.Sprint(v), func(r rune) bool { return !unicode.IsPrint(r) || unicode.IsSpace(r) })
	return strings.Join(parts, " ")
}

func checkText(project string, result map[string]any) string {
	var out strings.Builder
	fmt.Fprintf(&out, "Akashi / %s\n", terminalText(project))
	if result["action_needed"] == true {
		out.WriteString("Review these results before acting.\n")
	}
	fmt.Fprintln(&out, terminalText(result["summary"]))
	if warning, ok := result["scoring_warning"]; ok {
		fmt.Fprintln(&out, terminalText(warning))
	}
	// Show both sides of one open disagreement before the search excerpts.
	conflicts, _ := result["conflicts"].([]map[string]any)
	var top map[string]any
	highest := -1
	for _, c := range conflicts {
		severity, _ := c["severity"].(string)
		if rank := model.SeverityRank(severity); c["status"] == "open" && rank > highest {
			top, highest = c, rank
		}
	}
	if top != nil {
		fmt.Fprintf(&out, "\nOpen conflict / %s\n  A  %s\n  B  %s\n", top["id"], terminalText(top["outcome_a"]), terminalText(top["outcome_b"]))
	}
	for _, list := range []struct{ key, title string }{{"decisions", "Search matches"}, {"recent_activity", "Recent activity"}} {
		rows, _ := result[list.key].([]map[string]any)
		if len(rows) == 0 {
			continue
		}
		fmt.Fprintf(&out, "\n%s (%d)\n", list.title, len(rows))
		if list.key == "recent_activity" {
			out.WriteString("These entries may be unrelated.\n")
		}
		for _, row := range rows {
			at, _ := row["created_at"].(time.Time)
			author := terminalText(row["agent_id"])
			if row["source"] == "auto-hook" {
				author += " (automatic commit)"
			}
			fmt.Fprintf(&out, "\n%s / %s / %s\n  %s\n", at.UTC().Format(time.DateOnly), author, row["id"], compact.Truncate(terminalText(row["outcome"]), 280))
			if ref, ok := row["precedent_ref"].(*uuid.UUID); ok && ref != nil && *ref != uuid.Nil {
				fmt.Fprintf(&out, "  Cites %s\n", ref)
			}
			if count, ok := row["conflict_count"].(int); ok && count > 0 {
				fmt.Fprintf(&out, "  Open conflicts: %d\n", count)
			}
			if note, ok := row["context_note"]; ok {
				fmt.Fprintf(&out, "  %s\n", terminalText(note))
			}
		}
	}
	out.WriteString("\nExcerpts only. Use --json for the complete concise reply and review details.\n")
	return out.String()
}

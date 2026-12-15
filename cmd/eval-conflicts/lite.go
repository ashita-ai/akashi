package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"github.com/ashita-ai/akashi/internal/conflicts"
	"github.com/ashita-ai/akashi/internal/model"
)

// Decode a flat object one field at a time. Unmarshaling into a struct
// silently accepts duplicate (even contradictory) labels. Never forward a
// decoder error or a field name, either of which may contain private text.
func parseLitePair(line []byte) (conflicts.EvalPair, error) {
	var pair conflicts.EvalPair
	line = bytes.TrimSpace(line)
	if !utf8.Valid(line) || !json.Valid(line) || line[0] != '{' {
		return pair, errors.New("expected one UTF-8 JSON object")
	}
	dec := json.NewDecoder(bytes.NewReader(line))
	_, _ = dec.Token() // Opening brace of a valid object.
	fields := make(map[string]bool)
	for dec.More() {
		key, _ := dec.Token()
		name := key.(string)
		if fields[name] {
			return pair, errors.New("duplicate field")
		}
		fields[name] = true
		value, err := dec.Token()
		if err != nil {
			return pair, errors.New("invalid field value")
		}
		switch name {
		case "a", "b":
			text, ok := value.(string)
			if !ok || strings.TrimSpace(text) == "" || len(text) > model.MaxOutcomeLen {
				return pair, fmt.Errorf("%s must be a nonblank string of at most %d bytes", name, model.MaxOutcomeLen)
			}
			if name == "a" {
				pair.Input.OutcomeA = text
			} else {
				pair.Input.OutcomeB = text
			}
		case "conflict":
			label, ok := value.(bool)
			if !ok {
				return pair, errors.New("conflict must be true or false")
			}
			pair.ExpectedRelationship = "no_conflict"
			if label {
				pair.ExpectedRelationship = "contradiction"
			}
		case "family", "why":
			if _, ok := value.(string); !ok {
				return pair, fmt.Errorf("%s must be a string", name)
			}
		default:
			return pair, errors.New("unexpected field (allowed: a, b, conflict, family, why)")
		}
	}
	if !fields["a"] || !fields["b"] || !fields["conflict"] {
		return pair, errors.New("a, b and conflict are required")
	}
	// Every custom pair has two active decisions of the same type and project.
	pair.Input.TypeA, pair.Input.TypeB = "decision", "decision"
	pair.Input.ProjectA, pair.Input.ProjectB = "local", "local"
	return pair, nil
}

func readLitePairs(ctx context.Context, r io.Reader) ([]conflicts.EvalPair, error) {
	var pairs []conflicts.EvalPair
	scanner := bufio.NewScanner(r)
	scanner.Buffer(nil, 1<<20) // Allow JSON escapes and notes beyond two 32 KiB outcomes.
	for scanner.Scan() {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		line := len(pairs) + 1
		pair, err := parseLitePair(scanner.Bytes())
		if err != nil {
			return nil, fmt.Errorf("line %d: %w", line, err)
		}
		pair.Label = fmt.Sprintf("line %d", line)
		pairs = append(pairs, pair)
	}
	if scanner.Err() != nil {
		return nil, fmt.Errorf("cannot read line %d (keep each line below 1 MiB)", len(pairs)+1)
	}
	if len(pairs) == 0 {
		return nil, errors.New("empty pair file")
	}
	return pairs, nil
}

func runLiteEval(ctx context.Context, path string, checkOrder, save bool, costRatio, prevalence float64) int {
	var pairs []conflicts.EvalPair
	if path == "" {
		pairs = conflicts.DefaultEvalDataset()
	} else {
		file, err := os.Open(filepath.Clean(path))
		if err != nil {
			fmt.Fprintln(os.Stderr, "cannot open --pairs file")
			return 1
		}
		defer func() { _ = file.Close() }()
		pairs, err = readLitePairs(ctx, file)
		if err != nil {
			fmt.Fprintln(os.Stderr, "invalid --pairs file:", err)
			return 1
		}
	}

	evaluate := func() []conflicts.EvalResult {
		results := conflicts.EvaluateLite(pairs)
		if path != "" {
			for i := range results {
				results[i].Explanation = "" // Scorer explanations may quote the original decision.
			}
		}
		m := conflicts.ComputeMetrics(results)
		fmt.Printf("TP %d   FP %d   TN %d   FN %d\n", m.TruePositives, m.FalsePositives, m.TrueNegatives, m.FalseNegatives)
		fmt.Printf("Precision %.1f%%   Recall %.1f%%   F1 %.1f%%\n", 100*m.ConflictPrec, 100*m.ConflictRecall, 100*m.ConflictF1)
		for _, basis := range []string{conflicts.LitePattern, conflicts.LiteWordOverlap} {
			var tp, fp int
			for _, r := range results {
				if r.AlertBasis != basis {
					continue
				}
				if r.ConflictExpected {
					tp++
				} else {
					fp++
				}
			}
			fmt.Printf("  %s alerts   TP %d   FP %d\n", basis, tp, fp)
		}
		printCostReport(m, costRatio, prevalence)
		return results
	}
	fmt.Printf("Evaluating conflict detection in self-contained mode on %d labeled pairs (includes type and project checks, excludes retrieval)\n", len(pairs))
	forward := evaluate()
	var report any = forward
	changed := 0
	if checkOrder {
		for i := range pairs {
			pairs[i].Input = reverseInput(pairs[i].Input)
		}
		fmt.Println("Reversed order")
		reverse := evaluate()
		for i := range forward {
			if forward[i].ConflictActual != reverse[i].ConflictActual {
				changed++
			}
		}
		fmt.Printf("Matched %d pairs. %d changed alerts.\n", len(pairs), changed)
		report = map[string]any{"forward": forward, "reverse": reverse, "changed_alerts": changed}
	}
	if save {
		if err := saveResults("lite", report); err != nil {
			fmt.Fprintf(os.Stderr, "failed to save evaluation results: %v\n", err)
			return 1
		}
	}
	if changed != 0 || ctx.Err() != nil {
		return 1
	}
	return 0
}

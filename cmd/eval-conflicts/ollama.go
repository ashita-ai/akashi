package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/ashita-ai/akashi/internal/config"
	"github.com/ashita-ai/akashi/internal/conflicts"
)

// Keep the judge run independent of the HTTP server's request lifetime. Only
// the built-in fixtures go to the provider. Reports omit URLs and raw errors.
type judgeReport struct {
	Structured    bool       `json:"structured"`
	Model         string     `json:"model"`
	Timeout       string     `json:"timeout"`
	NoThink       bool       `json:"no_think"`
	Runs          []judgeRun `json:"runs"`
	Comparable    int        `json:"comparable"`
	ChangedAlerts int        `json:"changed_alerts"`
	ChangedClass  int        `json:"changed_class"`
}

type judgeRun struct {
	Reversed  bool                   `json:"reversed"`
	Metrics   conflicts.EvalMetrics  `json:"metrics"`
	Results   []conflicts.EvalResult `json:"results"`
	ElapsedMS []int64                `json:"elapsed_ms"`
}

func runOllama(ctx context.Context, checkOrder, save bool, costRatio, prevalence float64) int {
	cfg, err := config.LoadUnvalidated()
	if err != nil {
		fmt.Fprintln(os.Stderr, "invalid environment settings:", err)
		return 1
	}
	if strings.TrimSpace(cfg.ConflictLLMModel) == "" {
		fmt.Fprintln(os.Stderr, "set AKASHI_CONFLICT_LLM_MODEL to the Ollama judge model")
		return 1
	}
	judge := conflicts.NewOllamaJudge(conflicts.OllamaJudgeOptions{
		URL: cfg.OllamaURL, Model: cfg.ConflictLLMModel, NumThreads: cfg.ConflictLLMThreads,
		Timeout: cfg.ConflictOllamaTimeout, DisableThinking: cfg.ConflictOllamaNoThink, Structured: cfg.ConflictOllamaStructured,
	})
	pairs := conflicts.DefaultEvalDataset()
	report := judgeReport{
		Model: cfg.ConflictLLMModel, Timeout: cfg.ConflictOllamaTimeout.String(),
		NoThink: cfg.ConflictOllamaNoThink, Structured: cfg.ConflictOllamaStructured,
	}
	failed := false
	for _, reverse := range []bool{false, true} {
		if reverse && !checkOrder {
			break
		}
		run := evaluateJudge(ctx, judge, pairs, reverse)
		report.Runs = append(report.Runs, run)
		m := run.Metrics
		fmt.Printf("Open contradictions  reversed=%t  calls=%d/%d  errors=%d\n", reverse, len(run.Results), len(pairs), m.Errors)
		fmt.Printf("TP %d  FP %d  TN %d  FN %d  precision %.1f%%  recall %.1f%%  F1 %.1f%%\n", m.TruePositives, m.FalsePositives, m.TrueNegatives, m.FalseNegatives, 100*m.ConflictPrec, 100*m.ConflictRecall, 100*m.ConflictF1)
		if m.Errors != 0 || len(run.Results) != len(pairs) {
			failed = true
		} else {
			printCostReport(m, costRatio, prevalence)
		}
		if ctx.Err() != nil {
			failed = true
			break
		}
	}
	if len(report.Runs) == 2 {
		report.compare()
		fmt.Printf("Matched %d error-free pairs. %d changed alerts, %d changed relationship.\n", report.Comparable, report.ChangedAlerts, report.ChangedClass)
	}
	if save {
		if err := saveResults("ollama", report); err != nil {
			fmt.Fprintln(os.Stderr, "save Ollama evaluation:", err)
			return 1
		}
	}
	if failed {
		fmt.Fprintln(os.Stderr, "incomplete evaluation, metrics cover successful calls only")
		return 1
	}
	return 0
}

func (r *judgeReport) compare() {
	for i, b := range r.Runs[1].Results {
		a := r.Runs[0].Results[i]
		if a.Error != "" || b.Error != "" {
			continue
		}
		r.Comparable++
		if a.ConflictActual != b.ConflictActual {
			r.ChangedAlerts++
		}
		if a.ActualRelationship != b.ActualRelationship {
			r.ChangedClass++
		}
	}
}

func evaluateJudge(ctx context.Context, judge conflicts.Validator, pairs []conflicts.EvalPair, reverse bool) judgeRun {
	run := judgeRun{Reversed: reverse}
	for i, p := range pairs {
		if ctx.Err() != nil {
			break
		}
		input := p.Input
		if reverse {
			input = reverseInput(input)
		}
		start := time.Now()
		result, err := judge.Validate(ctx, input)
		run.ElapsedMS = append(run.ElapsedMS, time.Since(start).Milliseconds())
		r := conflicts.EvalResult{Label: p.Label, ExpectedRelationship: p.ExpectedRelationship, ConflictExpected: p.ExpectedRelationship == "contradiction"}
		switch {
		case errors.Is(err, context.DeadlineExceeded):
			r.Error = "timeout"
		case errors.Is(err, context.Canceled):
			r.Error = "canceled"
		case err != nil:
			r.Error = "validation failed"
		default:
			r.ActualRelationship = result.Relationship
			r.Correct = result.Relationship == p.ExpectedRelationship
			r.ConflictActual = result.Relationship == "contradiction"
			r.Explanation = result.Explanation
		}
		run.Results = append(run.Results, r)
		if i%10 == 0 {
			fmt.Fprintf(os.Stderr, "Ollama %d/%d  reversed=%t\n", i+1, len(pairs), reverse)
		}
	}
	run.Metrics = conflicts.ComputeMetrics(run.Results)
	return run
}

// Move all decision-specific context together, including timestamps. Pair
// similarities and citation linkage do not have an orientation.
func reverseInput(i conflicts.ValidateInput) conflicts.ValidateInput {
	i.OutcomeA, i.OutcomeB = i.OutcomeB, i.OutcomeA
	i.TypeA, i.TypeB = i.TypeB, i.TypeA
	i.AgentA, i.AgentB = i.AgentB, i.AgentA
	i.CreatedA, i.CreatedB = i.CreatedB, i.CreatedA
	i.ReasoningA, i.ReasoningB = i.ReasoningB, i.ReasoningA
	i.ProjectA, i.ProjectB = i.ProjectB, i.ProjectA
	i.TaskA, i.TaskB = i.TaskB, i.TaskA
	i.SessionIDA, i.SessionIDB = i.SessionIDB, i.SessionIDA
	i.FullOutcomeA, i.FullOutcomeB = i.FullOutcomeB, i.FullOutcomeA
	i.BranchA, i.BranchB = i.BranchB, i.BranchA
	i.TicketRefsA, i.TicketRefsB = i.TicketRefsB, i.TicketRefsA
	return i
}

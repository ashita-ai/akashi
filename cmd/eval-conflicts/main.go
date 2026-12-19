// eval-conflicts runs conflict detection evaluation against a running akashi instance.
//
// Modes:
//
//	--mode=validator  (default) Runs the hardcoded eval dataset through the LLM validator.
//	--mode=scorer     Computes scorer precision from adjudication labels.
//	--mode=ollama     Checks open contradictions directly against a configured Ollama judge.
//	--mode=lite       Measures Lite on labeled pairs locally, without a server or API keys.
//	--mode=benchmark  Runs the local scoring benchmark; no server or auth needed.
//	--mode=gold       Runs blind gold labels through the LLM validator. Talks to the
//	                  database directly (AKASHI_DB_DSN + OPENAI_API_KEY), not the server.
//
// Usage:
//
//	AKASHI_AGENT_ID=admin AKASHI_API_KEY=ak_... go run ./cmd/eval-conflicts
//	AKASHI_AGENT_ID=admin AKASHI_API_KEY=ak_... go run ./cmd/eval-conflicts --mode=scorer
//	AKASHI_URL=http://localhost:8081 AKASHI_AGENT_ID=admin AKASHI_API_KEY=ak_... go run ./cmd/eval-conflicts
//
// Environment variables:
//
//	AKASHI_URL       Base URL of the akashi server (default: http://localhost:8081)
//	AKASHI_AGENT_ID  Agent ID for authentication (required)
//	AKASHI_API_KEY   API key for admin authentication (required)
//	AKASHI_DB_DSN    Postgres DSN (gold mode only)
//	AKASHI_ORG_ID    Org whose gold labels to evaluate (gold mode, default: all-zero UUID)
//	OPENAI_API_KEY   OpenAI key for the judge under test (gold mode only)
//
// Use --save to persist results as JSON files in ./eval-results/.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/ashita-ai/akashi/internal/conflicts"
	"github.com/ashita-ai/akashi/internal/service/embedding"
)

func main() {
	os.Exit(run())
}

func run() int {
	mode := flag.String("mode", "validator", "evaluation mode: validator, scorer, lite, ollama, benchmark, gold, or audit")
	checkOrder := flag.Bool("check-order", false, "repeat each pair in reverse order (--mode=lite or --mode=ollama)")
	var pairsPath string
	flag.Func("pairs", "read labeled pairs from a local JSONL file (--mode=lite or --mode=audit)", func(path string) error {
		if strings.TrimSpace(path) == "" {
			return errors.New("expected a local JSONL file path")
		}
		pairsPath = path
		return nil
	})
	splitFlag := flag.String("split", "all", "gold/audit mode: deterministic candidate-pair split (dev, validation, locked-blind, or all)")
	releaseCandidate := flag.Bool("release-candidate", false, "gold/audit mode: unlock --split=locked-blind for release-candidate evaluation only")
	suppressionRate := flag.Float64("suppression-rate", 0.05, "audit mode (DB): suppression sampling probability used for IPW weights w=1/p")
	goldLimit := flag.Int("gold-limit", 200, "gold mode: max labeled pairs to evaluate (0 = all)")
	goldConc := flag.Int("gold-conc", 8, "gold mode: concurrent validator calls")
	goldModel := flag.String("gold-model", "gpt-4o-mini", "gold mode: OpenAI model to evaluate")
	goldTimeout := flag.Duration("gold-timeout", 15*time.Second, "gold mode: per-call deadline (raise for reasoning models)")
	goldClasses := flag.String("gold-classes", "", "gold mode: comma-separated expected relationships to evaluate (default: stratified across all). Use to measure the false-positive rate on the majority class, which is what bounds precision at a low base rate.")
	save := flag.Bool("save", false, "save results in a new private JSON file in ./eval-results/")
	costRatio := flag.Float64("cost-ratio", 0, "cost of a missed contradiction relative to one false alarm. When set with --prevalence, reports normalized expected cost, which answers whether the detector beats not running it at all.")
	prevalence := flag.Float64("prevalence", 0, "share of evaluated pairs that are genuine contradictions IN PRODUCTION (not in the eval sample). Required with --cost-ratio; precision moves with prevalence and a stratified sample's own rate would flatter the detector.")
	labelSens := flag.Float64("label-sensitivity", 0, "gold mode: measured sensitivity of the blind labeller that produced the gold corpus. Set together with --label-specificity to report a misclassification-corrected base rate. There is no default and there must not be one: these constants are a property of your labelling protocol, and a borrowed one silently rewrites every precision figure downstream.")
	labelSpec := flag.Float64("label-specificity", 0, "gold mode: measured specificity of the same labeller. Its complement is the labeller's false-flag rate, which must be below the observed base rate or the correction has no admissible answer at all.")
	labelN := flag.Int("label-calibration-n", 0, "gold mode: size of the re-rate sample --label-sensitivity and --label-specificity were measured on. Printed with the correction so a reader can tell a measurement from an assumption.")
	flag.Parse()

	// Reject misplaced local inputs before any provider or server setup.
	if flag.NArg() > 0 {
		fmt.Fprintln(os.Stderr, "unexpected positional arguments (use --mode=lite --pairs PATH for local data)")
		return 1
	}
	if pairsPath != "" && *mode != "lite" && *mode != "audit" {
		fmt.Fprintln(os.Stderr, "--pairs requires --mode=lite or --mode=audit")
		return 1
	}

	parsedSplit, err := conflicts.ParseGoldSplit(*splitFlag)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	if err := conflicts.ValidateSplitAccess(parsedSplit, *releaseCandidate); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}

	cal, err := parseLabelCalibration(*labelSens, *labelSpec, *labelN)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	if cal != nil && *mode != "gold" {
		// Accepting and ignoring them would let an operator believe a run was
		// noise-corrected when it was not.
		fmt.Fprintf(os.Stderr, "--label-sensitivity/--label-specificity apply to --mode=gold only (got --mode=%s)\n", *mode)
		return 1
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	if *checkOrder && *mode != "ollama" && *mode != "lite" {
		fmt.Fprintln(os.Stderr, "--check-order requires --mode=lite or --mode=ollama")
		return 1
	}
	if *mode == "ollama" {
		return runOllama(ctx, *checkOrder, *save, *costRatio, *prevalence)
	}
	if *mode == "lite" {
		return runLiteEval(ctx, pairsPath, *checkOrder, *save, *costRatio, *prevalence)
	}

	// Benchmark mode runs locally — no server or auth required.
	if *mode == "benchmark" {
		return runBenchmarkMode(ctx, *save)
	}

	// Candidate-level IPW audit mode (local JSONL via --pairs or direct Postgres via AKASHI_DB_DSN).
	if *mode == "audit" {
		return runCandidateAuditMode(ctx, pairsPath, parsedSplit, *releaseCandidate, *suppressionRate, *save)
	}

	// Gold mode talks to the database directly, not the server.
	if *mode == "gold" {
		return runGoldMode(ctx, *goldLimit, *goldConc, *goldModel, *goldTimeout, *goldClasses, parsedSplit, *releaseCandidate, *save, cal)
	}

	baseURL := os.Getenv("AKASHI_URL")
	if baseURL == "" {
		baseURL = "http://localhost:8081"
	}
	agentID := os.Getenv("AKASHI_AGENT_ID")
	if agentID == "" {
		fmt.Fprintln(os.Stderr, "AKASHI_AGENT_ID is required")
		return 1
	}
	apiKey := os.Getenv("AKASHI_API_KEY")
	if apiKey == "" {
		fmt.Fprintln(os.Stderr, "AKASHI_API_KEY is required")
		return 1
	}

	token, err := authenticate(ctx, baseURL, agentID, apiKey)
	if err != nil {
		fmt.Fprintf(os.Stderr, "auth failed: %v\n", err)
		return 1
	}

	fmt.Fprintf(os.Stderr, "targeting %s (mode=%s)\n", baseURL, *mode)

	switch *mode {
	case "validator":
		return runValidatorEval(ctx, baseURL, token, *save, *costRatio, *prevalence)
	case "scorer":
		return runScorerEval(ctx, baseURL, token, *save)
	default:
		fmt.Fprintf(os.Stderr, "unknown mode: %s (use 'validator', 'scorer', 'lite', 'ollama', 'benchmark', 'gold', or 'audit')\n", *mode)
		return 1
	}
}

func runValidatorEval(ctx context.Context, baseURL, token string, save bool, costRatio, prevalence float64) int {
	fmt.Fprintf(os.Stderr, "running validator eval dataset (%d pairs)...\n", len(conflicts.DefaultEvalDataset()))

	metrics, results, err := callValidatorEval(ctx, baseURL, token)
	if err != nil {
		fmt.Fprintf(os.Stderr, "eval failed: %v\n", err)
		return 1
	}

	fmt.Print(conflicts.FormatMetrics(metrics, results))
	printCostReport(metrics, costRatio, prevalence)

	if save {
		if err := saveResults("validator", map[string]any{
			"metrics": metrics,
			"results": results,
		}); err != nil {
			fmt.Fprintf(os.Stderr, "warning: failed to save results: %v\n", err)
		}
	}

	if metrics.Errors > 0 {
		fmt.Fprintf(os.Stderr, "\nFAIL: %d of %d validator calls failed\n", metrics.Errors, metrics.TotalPairs)
		return 1
	}
	if metrics.ConflictPrec < 0.80 {
		fmt.Fprintf(os.Stderr, "\nFAIL: conflict precision %.1f%% < 80%%\n", metrics.ConflictPrec*100)
		return 1
	}
	if metrics.ConflictRecall < 0.80 {
		fmt.Fprintf(os.Stderr, "\nFAIL: conflict recall %.1f%% < 80%%\n", metrics.ConflictRecall*100)
		return 1
	}
	fmt.Fprintf(os.Stderr, "\nPASS: precision=%.1f%% recall=%.1f%%\n", metrics.ConflictPrec*100, metrics.ConflictRecall*100)
	return 0
}

type scorerMethodResult struct {
	Precision      float64 `json:"precision"`
	TruePositives  int     `json:"true_positives"`
	FalsePositives int     `json:"false_positives"`
	TotalLabeled   int     `json:"total_labeled"`
}

type scorerEvalResult struct {
	Precision       float64                       `json:"precision"`
	TruePositives   int                           `json:"true_positives"`
	FalsePositives  int                           `json:"false_positives"`
	TotalLabeled    int                           `json:"total_labeled"`
	ByScoringMethod map[string]scorerMethodResult `json:"by_scoring_method,omitempty"`
	Message         string                        `json:"message,omitempty"`
}

func printScorerEvalResult(result scorerEvalResult) {
	fmt.Printf("Scorer Precision: %.1f%% (%d TP, %d FP, %d labeled)\n",
		result.Precision*100, result.TruePositives, result.FalsePositives, result.TotalLabeled)
	if len(result.ByScoringMethod) == 0 {
		return
	}
	methods := make([]string, 0, len(result.ByScoringMethod))
	for method := range result.ByScoringMethod {
		methods = append(methods, method)
	}
	sort.Strings(methods)
	fmt.Println("\nby scoring_method (channels reported separately):")
	for _, method := range methods {
		m := result.ByScoringMethod[method]
		fmt.Printf("  %-22s precision=%.1f%% (%d TP, %d FP, %d labeled)\n",
			method, m.Precision*100, m.TruePositives, m.FalsePositives, m.TotalLabeled)
	}
}

func runScorerEval(ctx context.Context, baseURL, token string, save bool) int {
	fmt.Fprintln(os.Stderr, "running scorer precision eval from adjudication labels...")

	result, err := callScorerEval(ctx, baseURL, token)
	if err != nil {
		fmt.Fprintf(os.Stderr, "eval failed: %v\n", err)
		return 1
	}

	if result.TotalLabeled == 0 {
		fmt.Fprintln(os.Stderr, "no labeled conflicts found — label some first:")
		fmt.Fprintln(os.Stderr, "  curl -X PUT "+strings.TrimSuffix(baseURL, "/")+"/v1/admin/conflicts/{id}/label \\")
		fmt.Fprintln(os.Stderr, "    -H 'Authorization: Bearer ...' \\")
		fmt.Fprintln(os.Stderr, "    -d '{\"label\": \"genuine\"}'")
		return 0
	}

	printScorerEvalResult(result)

	if save {
		if err := saveResults("scorer", result); err != nil {
			fmt.Fprintf(os.Stderr, "warning: failed to save results: %v\n", err)
		}
	}

	return 0
}

func saveResults(mode string, data any) error {
	dir := "eval-results"
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return fmt.Errorf("create dir: %w", err)
	}

	out, err := json.MarshalIndent(data, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal: %w", err)
	}

	// Two comparisons can finish in the same second. Create owner-only
	// files exclusively so neither can replace the other's evidence.
	pattern := fmt.Sprintf("%s_%s_*.json", mode, time.Now().Format("2006-01-02T15-04-05"))
	f, err := os.CreateTemp(dir, pattern)
	if err != nil {
		return fmt.Errorf("create results file: %w", err)
	}
	_, writeErr := f.Write(out)
	if err := errors.Join(writeErr, f.Close()); err != nil {
		_ = os.Remove(f.Name())
		return fmt.Errorf("write: %w", err)
	}
	fmt.Fprintf(os.Stderr, "results saved to %s\n", f.Name())
	return nil
}

func authenticate(ctx context.Context, baseURL, agentID, apiKey string) (string, error) {
	authURL, err := url.JoinPath(baseURL, "/auth/token")
	if err != nil {
		return "", fmt.Errorf("build auth URL: %w", err)
	}
	body, _ := json.Marshal(map[string]string{"agent_id": agentID, "api_key": apiKey})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, authURL, bytes.NewReader(body)) //nolint:gosec // URL is operator-provided via AKASHI_URL env var
	if err != nil {
		return "", fmt.Errorf("create request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")

	client := &http.Client{Timeout: 30 * time.Second}
	resp, err := client.Do(req) //nolint:gosec // req uses operator-provided URL via AKASHI_URL env var
	if err != nil {
		return "", fmt.Errorf("request: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return "", fmt.Errorf("status %d: %s", resp.StatusCode, string(respBody))
	}

	var result struct {
		Data struct {
			Token string `json:"token"`
		} `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return "", fmt.Errorf("decode: %w", err)
	}
	if result.Data.Token == "" {
		return "", fmt.Errorf("empty token in response")
	}
	return result.Data.Token, nil
}

type validatorEvalResponse struct {
	Metrics conflicts.EvalMetrics  `json:"metrics"`
	Results []conflicts.EvalResult `json:"results"`
}

func callValidatorEval(ctx context.Context, baseURL, token string) (conflicts.EvalMetrics, []conflicts.EvalResult, error) {
	evalURL, err := url.JoinPath(baseURL, "/v1/admin/conflicts/eval")
	if err != nil {
		return conflicts.EvalMetrics{}, nil, fmt.Errorf("build eval URL: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, evalURL, bytes.NewReader([]byte("{}"))) //nolint:gosec // URL is operator-provided via AKASHI_URL env var
	if err != nil {
		return conflicts.EvalMetrics{}, nil, fmt.Errorf("create request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)

	client := &http.Client{Timeout: 10 * time.Minute} // LLM calls can be slow.
	resp, err := client.Do(req)                       //nolint:gosec // req uses operator-provided URL
	if err != nil {
		return conflicts.EvalMetrics{}, nil, fmt.Errorf("request: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
		return conflicts.EvalMetrics{}, nil, fmt.Errorf("status %d: %s", resp.StatusCode, string(respBody))
	}

	var envelope struct {
		Data validatorEvalResponse `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&envelope); err != nil {
		return conflicts.EvalMetrics{}, nil, fmt.Errorf("decode: %w", err)
	}
	return envelope.Data.Metrics, envelope.Data.Results, nil
}

func runBenchmarkMode(parentCtx context.Context, save bool) int {
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))

	provider, err := newBenchmarkProvider(logger)
	if err != nil {
		fmt.Fprintf(os.Stderr, "failed to create embedding provider: %v\n", err)
		return 1
	}

	modelName := embedding.ProviderModelName(provider)
	fmt.Fprintf(os.Stderr, "benchmarking model: %s (%d dimensions)\n", modelName, provider.Dimensions())

	ctx, cancel := context.WithTimeout(parentCtx, 10*time.Minute)
	defer cancel()

	result, err := conflicts.RunBenchmark(ctx, conflicts.BenchmarkConfig{
		Provider: provider,
		Logger:   logger,
		Dataset:  conflicts.BenchmarkDataset(),
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "benchmark failed: %v\n", err)
		return 1
	}

	// Print summary.
	fmt.Printf("\n=== Embedding Model Benchmark: %s ===\n", result.ModelName)
	fmt.Printf("Dimensions: %d\n", result.Dimensions)
	fmt.Printf("Dataset:    %d pairs\n", result.DatasetSize)
	fmt.Printf("Latency:    %.0f ms (total batch embed)\n\n", result.EmbeddingLatencyMs)

	fmt.Printf("Similarity Distribution:\n")
	fmt.Printf("  Topic Sim:    mean=%.3f  stddev=%.3f  P25=%.3f  P50=%.3f  P75=%.3f\n",
		result.SimilarityStats.TopicSimMean, result.SimilarityStats.TopicSimStdDev,
		result.SimilarityStats.TopicSimP25, result.SimilarityStats.TopicSimP50, result.SimilarityStats.TopicSimP75)
	fmt.Printf("  Outcome Div:  mean=%.3f  P25=%.3f  P50=%.3f  P75=%.3f\n",
		result.SimilarityStats.OutcomeDivMean,
		result.SimilarityStats.OutcomeDivP25, result.SimilarityStats.OutcomeDivP50, result.SimilarityStats.OutcomeDivP75)
	fmt.Printf("  Genuine:      topic_sim=%.3f  outcome_div=%.3f\n\n",
		result.SimilarityStats.GenuineTopicSim, result.SimilarityStats.GenuineOutDiv)

	fmt.Printf("Optimal Thresholds:\n")
	fmt.Printf("  ClaimTopicSimFloor:    %.2f\n", result.OptimalClaimTopicSim)
	fmt.Printf("  ClaimDivFloor:         %.2f\n", result.OptimalClaimDiv)
	fmt.Printf("  DecisionTopicSimFloor: %.2f\n\n", result.OptimalDecisionTopicSim)

	fmt.Printf("Performance at Optimal:\n")
	fmt.Printf("  Precision: %.1f%%\n", result.PrecisionAtOptimal*100)
	fmt.Printf("  Recall:    %.1f%%\n", result.RecallAtOptimal*100)
	fmt.Printf("  F1:        %.1f%%\n\n", result.F1AtOptimal*100)

	// Derive thresholds from stats.
	claimSim, claimDiv, decSim := conflicts.DeriveThresholds(result.SimilarityStats)
	fmt.Printf("Auto-Derived Thresholds (from stats):\n")
	fmt.Printf("  ClaimTopicSimFloor:    %.2f\n", claimSim)
	fmt.Printf("  ClaimDivFloor:         %.2f\n", claimDiv)
	fmt.Printf("  DecisionTopicSimFloor: %.2f\n\n", decSim)

	// Suggested config snippet.
	fmt.Printf("Suggested config/profile entry:\n")
	fmt.Printf("  \"%s\": {\n", modelName)
	fmt.Printf("    claimTopicSimFloor:    %.2f,\n", result.OptimalClaimTopicSim)
	fmt.Printf("    claimDivFloor:         %.2f,\n", result.OptimalClaimDiv)
	fmt.Printf("    decisionTopicSimFloor: %.2f,\n", result.OptimalDecisionTopicSim)
	fmt.Printf("  }\n")

	if save {
		if err := saveResults("benchmark", result); err != nil {
			fmt.Fprintf(os.Stderr, "warning: failed to save results: %v\n", err)
		}
	}
	return 0
}

// newBenchmarkProvider creates an embedding provider from environment variables.
// Supports OLLAMA_URL/OLLAMA_MODEL for Ollama and OPENAI_API_KEY/AKASHI_EMBEDDING_MODEL for OpenAI.
func newBenchmarkProvider(logger *slog.Logger) (embedding.Provider, error) {
	providerType := os.Getenv("AKASHI_EMBEDDING_PROVIDER")
	if providerType == "" {
		providerType = "auto"
	}

	dims := 1024
	if d := os.Getenv("AKASHI_EMBEDDING_DIMENSIONS"); d != "" {
		n, err := strconv.Atoi(d)
		if err != nil {
			return nil, fmt.Errorf("invalid AKASHI_EMBEDDING_DIMENSIONS: %w", err)
		}
		dims = n
	}

	switch providerType {
	case "openai":
		apiKey := os.Getenv("OPENAI_API_KEY")
		if apiKey == "" {
			return nil, fmt.Errorf("OPENAI_API_KEY is required for openai provider")
		}
		model := os.Getenv("AKASHI_EMBEDDING_MODEL")
		if model == "" {
			model = "text-embedding-3-small"
		}
		logger.Info("benchmark: using OpenAI provider", "model", model, "dims", dims)
		return embedding.NewOpenAIProvider(apiKey, model, dims)
	case "ollama", "auto":
		ollamaURL := os.Getenv("OLLAMA_URL")
		if ollamaURL == "" {
			ollamaURL = "http://localhost:11434"
		}
		model := os.Getenv("OLLAMA_MODEL")
		if model == "" {
			model = "mxbai-embed-large"
		}
		logger.Info("benchmark: using Ollama provider", "url", ollamaURL, "model", model, "dims", dims)
		return embedding.NewOllamaProvider(ollamaURL, model, dims), nil
	default:
		return nil, fmt.Errorf("unsupported embedding provider: %s", providerType)
	}
}

func callScorerEval(ctx context.Context, baseURL, token string) (scorerEvalResult, error) {
	evalURL, err := url.JoinPath(baseURL, "/v1/admin/scorer-eval")
	if err != nil {
		return scorerEvalResult{}, fmt.Errorf("build eval URL: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, evalURL, bytes.NewReader([]byte("{}"))) //nolint:gosec // URL is operator-provided via AKASHI_URL env var
	if err != nil {
		return scorerEvalResult{}, fmt.Errorf("create request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)

	client := &http.Client{Timeout: 30 * time.Second}
	resp, err := client.Do(req) //nolint:gosec // req uses operator-provided URL
	if err != nil {
		return scorerEvalResult{}, fmt.Errorf("request: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
		return scorerEvalResult{}, fmt.Errorf("status %d: %s", resp.StatusCode, string(respBody))
	}

	var envelope struct {
		Data scorerEvalResult `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&envelope); err != nil {
		return scorerEvalResult{}, fmt.Errorf("decode: %w", err)
	}
	return envelope.Data, nil
}

// runGoldMode evaluates the live validator against blind gold labels.
//
// Unlike --mode=validator, which runs the hand-written DefaultEvalDataset, this
// mode reads real scored pairs and their blind classifications from
// conflict_gold_labels. That distinction is the point: the hand-written dataset
// scored a perfect 1.000/1.000 while the shipped detector was running at 3.4%
// precision, because a dataset written from the same intuitions as the prompt
// cannot falsify that prompt.
//
// Requires AKASHI_DB_DSN (direct database access) and OPENAI_API_KEY.
func runGoldMode(ctx context.Context, limit, conc int, model string, timeout time.Duration, classes string, split conflicts.GoldSplit, releaseCandidate bool, save bool, cal *conflicts.LabelCalibration) int {
	if err := conflicts.ValidateSplitAccess(split, releaseCandidate); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	if limit < 0 {
		fmt.Fprintf(os.Stderr, "--gold-limit must be non-negative (got %d)\n", limit)
		return 1
	}
	if conc <= 0 {
		fmt.Fprintf(os.Stderr, "--gold-conc must be positive (got %d)\n", conc)
		return 1
	}
	dsn := os.Getenv("AKASHI_DB_DSN")
	if dsn == "" {
		fmt.Fprintln(os.Stderr, "gold mode requires AKASHI_DB_DSN")
		return 1
	}
	apiKey := os.Getenv("OPENAI_API_KEY")
	if apiKey == "" {
		fmt.Fprintln(os.Stderr, "gold mode requires OPENAI_API_KEY")
		return 1
	}
	orgID := os.Getenv("AKASHI_ORG_ID")
	if orgID == "" {
		orgID = "00000000-0000-0000-0000-000000000000"
	}

	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		fmt.Fprintln(os.Stderr, "open db:", err)
		return 1
	}
	defer pool.Close()

	pairs, err := conflicts.LoadGoldPairs(ctx, pool, orgID, 0)
	if err != nil {
		fmt.Fprintln(os.Stderr, "load gold:", err)
		return 1
	}
	if len(pairs) == 0 {
		fmt.Fprintln(os.Stderr, "no gold labels found for org", orgID)
		return 1
	}
	if split != conflicts.SplitAll {
		inSplit := pairs[:0:0]
		for _, p := range pairs {
			if conflicts.AssignGoldSplit(p.DecisionAID, p.DecisionBID) == split {
				inSplit = append(inSplit, p)
			}
		}
		if len(inSplit) == 0 {
			fmt.Fprintf(os.Stderr, "no gold pairs matched --split=%s\n", split)
			return 1
		}
		pairs = inSplit
	}
	fmt.Println(conflicts.GoldSummary(pairs))

	// Corpus class counts come from the labels just loaded, never from a
	// constant. The projection below divides by these, so a frozen snapshot
	// would silently misreport precision the moment the label set changed —
	// and the label set is expected to grow.
	corpusSizes := map[string]int{}
	for _, p := range pairs {
		corpusSizes[p.ExpectedRelationship]++
	}

	if classes != "" {
		want, err := parseGoldClasses(classes)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		filtered := pairs[:0:0]
		for _, p := range pairs {
			if want[p.ExpectedRelationship] {
				filtered = append(filtered, p)
			}
		}
		if len(filtered) == 0 {
			fmt.Fprintf(os.Stderr, "no gold pairs matched --gold-classes=%q\n", classes)
			return 1
		}
		if limit > 0 {
			filtered = spread(filtered, limit)
		}
		pairs = filtered
	} else {
		pairs = stratifyGold(pairs, limit)
	}
	fmt.Println("sampled \u2192", conflicts.GoldSummary(pairs))

	v := conflicts.NewOpenAIValidator(apiKey, model, conflicts.WithRequestTimeout(timeout))
	results := make([]conflicts.EvalResult, len(pairs))
	sem := make(chan struct{}, conc)
	var wg sync.WaitGroup
	for i, p := range pairs {
		wg.Add(1)
		go func(i int, p conflicts.EvalPair) {
			defer wg.Done()
			er := conflicts.EvalResult{
				Label:                p.Label,
				ScoringMethod:        p.ScoringMethod,
				ExpectedRelationship: p.ExpectedRelationship,
			}
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				er.Error = ctx.Err().Error()
				results[i] = er
				return
			}
			if ctx.Err() != nil {
				er.Error = ctx.Err().Error()
				results[i] = er
				return
			}
			res, err := v.Validate(ctx, p.Input)
			if err != nil {
				er.Error = err.Error()
			} else {
				er.ActualRelationship = res.Relationship
				er.Correct = conflicts.RelationshipEquivalent(p.ExpectedRelationship, res.Relationship)
				er.ConflictExpected = p.ExpectedRelationship == "contradiction"
				er.ConflictActual = res.Relationship == "contradiction"
				er.Explanation = res.Explanation
			}
			results[i] = er
		}(i, p)
	}
	wg.Wait()

	// The full report is printed regardless: the operator paid for this run and
	// must see every number. reportGold's error only decides the exit code.
	reportErr := reportGold(results, model, corpusSizes, cal)
	if save {
		if err := saveResults("gold", results); err != nil {
			fmt.Fprintln(os.Stderr, "save:", err)
			return 1
		}
	}
	if reportErr != nil {
		fmt.Fprintf(os.Stderr, "\nFAIL: %v\n", reportErr)
		if errors.Is(reportErr, errIncompleteEval) {
			return 1
		}
		return exitBaseRateUnestablished
	}
	return 0
}

// exitBaseRateUnestablished is the exit code of a gold run whose label-noise
// correction came out inadmissible.
//
// It is distinct from 1 because nothing about the run failed: every figure was
// computed and printed. What the code says is narrower — do not trust the base
// rate those figures divide by. A CI job checking $? must not read a green run
// off a base rate the tool has just declared unestablished, which is what
// happened while this path only printed a warning.
const exitBaseRateUnestablished = 2

// stratifyGold oversamples the rare, decision-relevant classes so a bounded run
// still measures contradiction recall. reportGold re-weights back to true class
// sizes before quoting precision.
func stratifyGold(pairs []conflicts.EvalPair, limit int) []conflicts.EvalPair {
	if limit <= 0 || len(pairs) <= limit {
		return pairs
	}
	byRel := map[string][]conflicts.EvalPair{}
	for _, p := range pairs {
		byRel[p.ExpectedRelationship] = append(byRel[p.ExpectedRelationship], p)
	}
	// Reserve a row per represented class when possible. Within the cap,
	// preserve the usual quotas and prioritize contradiction recall. Reuse
	// any spare slots when a class is smaller than its quota.
	classes := []string{"contradiction", "complementary", "supersession", "unrelated"}
	quota := make(map[string]int, len(classes))
	remaining := limit
	allocate := func(rel string, target int) {
		n := min(remaining, max(0, min(target, len(byRel[rel]))-quota[rel]))
		quota[rel] += n
		remaining -= n
	}
	for _, rel := range classes {
		allocate(rel, 1)
	}
	allocate("supersession", limit/4)
	allocate("unrelated", limit/20)
	kept := make([]conflicts.EvalPair, 0, limit)
	for _, rel := range classes {
		allocate(rel, limit)
		kept = append(kept, spread(byRel[rel], quota[rel])...)
	}
	return kept
}

// spread samples n items evenly across the slice rather than taking the first n,
// which would draw every pair from one time window.
func spread(ps []conflicts.EvalPair, n int) []conflicts.EvalPair {
	if n <= 0 {
		return nil
	}
	if len(ps) <= n {
		return ps
	}
	// Sample the midpoint of each equal-width interval. Rounding the
	// stride first would sample only the oldest half when len(ps) ≈ 2n-1.
	out := make([]conflicts.EvalPair, n)
	for i := range n {
		out[i] = ps[(2*i+1)*len(ps)/(2*n)]
	}
	return out
}

// parseGoldClasses maps the --gold-classes argument onto the internal
// relationship vocabulary.
//
// An operator reads class names out of conflict_gold_labels, where they are
// gold labels ("related_not_contradicting"), but EvalPair carries the mapped
// validator vocabulary ("complementary"). Accepting only the mapped form makes
// the obvious invocation match zero pairs, and the run then measures nothing
// while looking like it worked. Both spellings are accepted, and an
// unrecognised one is an error rather than an empty filter.
func parseGoldClasses(arg string) (map[string]bool, error) {
	// Only the "related" class differs between the two vocabularies; the rest
	// are spelled identically, which is exactly why the mismatch is easy to
	// miss and worth handling explicitly.
	alias := map[string]string{
		conflicts.GoldRelated: "complementary",
		"contradiction":       "contradiction",
		"supersession":        "supersession",
		"complementary":       "complementary",
		"refinement":          "complementary",
		"unrelated":           "unrelated",
	}
	want := map[string]bool{}
	for _, raw := range strings.Split(arg, ",") {
		c := strings.TrimSpace(raw)
		if c == "" {
			continue
		}
		mapped, ok := alias[c]
		if !ok {
			return nil, fmt.Errorf("unknown --gold-classes value %q (want one of: contradiction, supersession, related_not_contradicting, unrelated)", c)
		}
		want[mapped] = true
	}
	if len(want) == 0 {
		return nil, fmt.Errorf("--gold-classes was empty")
	}
	return want, nil
}

var errIncompleteEval = errors.New("incomplete evaluation")

// reportGold prints the gold-set report and fails on missing validator
// responses or an inadmissible label-noise correction.
//
// The error is returned rather than printed and swallowed so the caller can
// fail the run. It is produced mid-report and returned at the end, never early:
// an inadmissible correction invalidates the base rate, not the run, and the
// operator still gets the confusion matrix.
func reportGold(results []conflicts.EvalResult, model string, corpusSizes map[string]int, cal *conflicts.LabelCalibration) error {
	m := conflicts.ComputeMetrics(results)
	fmt.Printf("\n=== gold-set eval (model=%s, n=%d, errors=%d) ===\n", model, m.TotalPairs, m.Errors)
	if m.Errors == m.TotalPairs {
		return fmt.Errorf("%w: no successful validator calls", errIncompleteEval)
	}
	fmt.Printf("relationship accuracy  : %.1f%%\n", m.RelationshipAcc*100)

	conf := map[string]map[string]int{}
	for _, r := range results {
		if r.Error != "" {
			continue
		}
		if conf[r.ExpectedRelationship] == nil {
			conf[r.ExpectedRelationship] = map[string]int{}
		}
		conf[r.ExpectedRelationship][r.ActualRelationship]++
	}

	if len(conf[conflicts.GoldContradiction]) > 0 {
		fmt.Printf("contradiction precision: %.1f%%  recall: %.1f%%  F1: %.3f  (stratified sample)\n",
			m.ConflictPrec*100, m.ConflictRecall*100, m.ConflictF1)
	}

	// Sample precision flatters the judge because contradictions are
	// oversampled. Re-weight per-class flag rates by true corpus sizes.
	proj := conflicts.ProjectCorpusPrecision(conf, corpusSizes)

	// Resolve the correction before printing anything it invalidates. The
	// headline queue line is the one that gets screenshotted, grepped and
	// pasted into a dashboard; a caveat printed below it does not travel with
	// it. If the base rate cannot be established, that has to be on the same
	// line as the number it disqualifies.
	var (
		corrected     float64
		correctionErr error
	)
	correctable := cal != nil && proj.BaseRate > 0
	if correctable {
		corrected, correctionErr = conflicts.CorrectedBaseRate(proj.BaseRate, *cal)
	}
	unestablished := ""
	if correctionErr != nil {
		unestablished = "  [BASE RATE UNESTABLISHED - see label-noise correction below]"
	}

	// A filtered or incomplete sample cannot support a projection if it
	// would implicitly give any missing class a zero false-flag rate.
	var missing []string
	for class, size := range corpusSizes {
		if size > 0 && len(conf[class]) == 0 {
			missing = append(missing, class)
		}
	}
	sort.Strings(missing)
	switch {
	case m.Errors > 0:
		fmt.Printf("corpus-projected queue : unavailable (%d failed calls)%s\n", m.Errors, unestablished)
	case len(conf[conflicts.GoldContradiction]) == 0 && proj.SampleEvaluated > 0:
		fmt.Printf("no contradiction-class pairs evaluated — this run measures the false-positive rate: %.2f%% (%.0f of %.0f)\n",
			proj.SampleFalseFlagRate*100, proj.SampleFalseFlags, proj.SampleEvaluated)
	case len(missing) > 0:
		fmt.Printf("corpus-projected queue : unavailable (missing classes: %s)%s\n", strings.Join(missing, ", "), unestablished)
	case proj.Measurable:
		fmt.Printf("corpus-projected queue : %.0f pairs, precision %.1f%% (base rate %.1f%%, lift %.1fx)%s\n",
			proj.Flagged, proj.Precision*100, proj.BaseRate*100, proj.Lift, unestablished)
		fmt.Printf("                         95%% CI %.1f%%-%.1f%% (queue-size sampling only; the per-class flag rates are estimates too)\n",
			proj.PrecisionLo*100, proj.PrecisionHi*100)
	default:
		fmt.Printf("corpus-projected queue : no flags, precision unavailable%s\n", unestablished)
	}
	if cal != nil {
		if correctable {
			printLabelNoiseCorrection(proj.BaseRate, *cal, corrected, correctionErr)
		} else {
			// The operator passed the calibration flags and paid for the run.
			// Skipping the correction without saying so leaves them believing
			// the printed figures were noise-corrected when they were not.
			// Rogan-Gladen corrects an observed base rate, and there is none:
			// nothing in the loaded corpus carries the contradiction label.
			fmt.Println("\n=== label-noise correction: SKIPPED ===")
			fmt.Printf("No correction was applied. The loaded gold corpus holds %d pairs and none are labelled %q,\n",
				proj.CorpusSize, conflicts.GoldContradiction)
			fmt.Println("so the observed base rate is 0% and there is nothing for the correction to divide.")
			fmt.Println("Load a corpus containing contradiction-labelled rows, or drop the --label-* flags.")
		}
	}

	fmt.Println("\ngold (row) \u2192 validator (col):")
	rels := make([]string, 0, len(conf))
	for k := range conf {
		rels = append(rels, k)
	}
	sort.Strings(rels)
	for _, e := range rels {
		acts := make([]string, 0, len(conf[e]))
		total := 0
		for k, n := range conf[e] {
			acts = append(acts, k)
			total += n
		}
		sort.Strings(acts)
		fmt.Printf("  %-14s ", e)
		for _, a := range acts {
			fmt.Printf("%s=%d (%.0f%%)  ", a, conf[e][a], float64(conf[e][a])/float64(total)*100)
		}
		fmt.Println()
	}
	printScoringMethodBreakdown(results)

	if m.Errors > 0 {
		return fmt.Errorf("%w: %d of %d validator calls failed", errIncompleteEval, m.Errors, m.TotalPairs)
	}
	if correctionErr != nil {
		return fmt.Errorf("label-noise correction is inadmissible, so the base rate is not established: %w", correctionErr)
	}
	return nil
}

// printScoringMethodBreakdown reports metrics separately for each distinct
// scoring_method channel (never pooling binding_v1 with binding_extracted_v1 or
// LLM channels). Silent when no result carries a scoring_method.
func printScoringMethodBreakdown(results []conflicts.EvalResult) {
	byMethod := make(map[string][]conflicts.EvalResult)
	hasAnyMethod := false
	for _, r := range results {
		key := strings.TrimSpace(r.ScoringMethod)
		if key != "" {
			hasAnyMethod = true
		} else {
			key = "(unspecified)"
		}
		byMethod[key] = append(byMethod[key], r)
	}
	if !hasAnyMethod {
		return
	}

	methods := make([]string, 0, len(byMethod))
	for m := range byMethod {
		methods = append(methods, m)
	}
	sort.Strings(methods)

	fmt.Println("\nby scoring_method (channels reported separately):")
	for _, method := range methods {
		m := conflicts.ComputeMetrics(byMethod[method])
		fmt.Printf("  %-22s n=%-4d precision=%5.1f%%  recall=%5.1f%%  acc=%5.1f%%  (TP=%d FP=%d FN=%d err=%d)\n",
			method, m.TotalPairs, m.ConflictPrec*100, m.ConflictRecall*100, m.RelationshipAcc*100,
			m.TruePositives, m.FalsePositives, m.FalseNegatives, m.Errors)
	}
}

// parseLabelCalibration turns the --label-* flags into a calibration, or nil
// when the operator did not ask for the correction.
//
// The constants are deliberately not defaulted. Akashi's own 0.817/0.943 pair
// is prose-derived from a 200-pair re-rate whose per-pair agreement rows were
// never published; baking it in would turn a sensitivity-analysis input into
// something a reader would take for a measurement. A half-specified
// calibration is an error rather than a skipped report, because a gold run
// costs money and an operator who asked for the correction should find out
// before the bill, not after.
func parseLabelCalibration(sens, spec float64, n int) (*conflicts.LabelCalibration, error) {
	if sens == 0 && spec == 0 {
		if n != 0 {
			return nil, fmt.Errorf("--label-calibration-n given without --label-sensitivity and --label-specificity")
		}
		return nil, nil
	}
	if sens <= 0 || sens > 1 {
		return nil, fmt.Errorf("--label-sensitivity must be in (0,1], got %v", sens)
	}
	if spec <= 0 || spec > 1 {
		return nil, fmt.Errorf("--label-specificity must be in (0,1], got %v", spec)
	}
	if n < 0 {
		return nil, fmt.Errorf("--label-calibration-n must not be negative, got %d", n)
	}
	return &conflicts.LabelCalibration{Sensitivity: sens, Specificity: spec, N: n}, nil
}

// printLabelNoiseCorrection reports what the corpus base rate becomes once the
// noise in the reference labels is accounted for — including, and especially,
// when the answer is that it cannot be established at all.
//
// The correction is resolved by the caller, before the projection figures are
// printed, so that the headline queue line can be marked inline rather than
// contradicted several lines later. This function only renders that result;
// reportGold owns the error and the non-zero exit that follows from it.
func printLabelNoiseCorrection(observed float64, cal conflicts.LabelCalibration, corrected float64, err error) {
	fmt.Printf("\n=== label-noise correction (labeller Se %.1f%%, Sp %.1f%%", cal.Sensitivity*100, cal.Specificity*100)
	if cal.N > 0 {
		fmt.Printf(", re-rated on n=%d", cal.N)
	}
	fmt.Println(") ===")

	if err != nil {
		fmt.Printf("WARNING: the observed base rate of %.3f%% cannot be corrected with this calibration.\n", observed*100)
		fmt.Printf("  %v\n", err)
		// Stated here as well as inside the error: the degenerate-denominator
		// path does not mention it, and the positivity condition is the whole
		// reason a run can arrive at no admissible answer.
		fmt.Printf("  Positivity condition: the labeller's false-flag rate (1 - specificity = %.3f%%) must be below the observed base rate (%.3f%%).\n",
			(1-cal.Specificity)*100, observed*100)
		fmt.Println("  Every precision, lift and cost-ratio figure above rests on that base rate. Treat them as unestablished;")
		fmt.Println("  the queue line above is marked [BASE RATE UNESTABLISHED] for that reason.")
		fmt.Printf("  The rest of the report still prints; this run will exit %d.\n", exitBaseRateUnestablished)
		return
	}
	fmt.Printf("observed base rate %.3f%% → corrected %.3f%% (Rogan-Gladen; this calibration widens the interval %.2fx)\n",
		observed*100, corrected*100, cal.VarianceAmplification())
}

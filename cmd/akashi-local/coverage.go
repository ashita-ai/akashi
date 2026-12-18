package main

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"time"

	"github.com/ashita-ai/akashi/receipt"
)

const (
	inventoryByteLimit = 32 << 20
	inventoryRowLimit  = 25_000
)

func readInventory[T receipt.Plan | receipt.Trail](path string, digest io.Writer) ([]T, error) {
	f, err := openInput(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	return scanInventory[T](f, digest, inventoryByteLimit, inventoryRowLimit)
}

func scanInventory[T receipt.Plan | receipt.Trail](input io.Reader, digest io.Writer, maxBytes int64, maxRows int) ([]T, error) {
	limited := &io.LimitedReader{R: input, N: maxBytes + 1}
	// Hash the exact stream that was parsed, including line separators.
	scan := bufio.NewScanner(io.TeeReader(limited, digest))
	scan.Buffer(nil, (1<<20)+2)
	var rows []T
	for scan.Scan() {
		if len(rows) >= maxRows {
			return nil, fmt.Errorf("more than %d rows", maxRows)
		}
		v, err := receipt.Decode[T](bytes.NewReader(scan.Bytes()))
		if err != nil {
			return nil, fmt.Errorf("line %d: %w", len(rows)+1, err)
		}
		rows = append(rows, v)
	}
	if scan.Err() != nil || limited.N == 0 {
		return nil, errors.New("incomplete or oversized inventory input")
	}
	return rows, nil
}

type fileCoverage struct {
	receipt.Coverage
	InventorySHA256 string `json:"inventory_sha256"`
	TrailsSHA256    string `json:"trails_sha256"`
}

func coverageReport(policy, inventory, trails, pinned string) (fileCoverage, error) {
	p, err := readReceipt[receipt.Policy](policy)
	if err != nil {
		return fileCoverage{}, fmt.Errorf("policy: %w", err)
	}
	ledgerHash, trailHash := sha256.New(), sha256.New()
	plans, err := readInventory[receipt.Plan](inventory, ledgerHash)
	if err != nil {
		return fileCoverage{}, fmt.Errorf("inventory: %w", err)
	}
	inventoryDigest := hex.EncodeToString(ledgerHash.Sum(nil))
	if pinned != "" && pinned != inventoryDigest {
		return fileCoverage{}, errors.New("inventory differs from independently supplied digest")
	}
	records, err := readInventory[receipt.Trail](trails, trailHash)
	if err != nil {
		return fileCoverage{}, fmt.Errorf("trails: %w", err)
	}
	report, err := receipt.Reconcile(p, plans, records, time.Now())
	if err != nil {
		return fileCoverage{}, err
	}
	return fileCoverage{Coverage: report, InventorySHA256: inventoryDigest, TrailsSHA256: hex.EncodeToString(trailHash.Sum(nil))}, nil
}

func runCoverage(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("receipt coverage", flag.ContinueOnError)
	fs.SetOutput(stderr)
	policy := fs.String("policy", "", "trusted policy file")
	inventory := fs.String("inventory", "", "independent execution ledger, one expected plan per line")
	trails := fs.String("trails", "", "one signed trail per line")
	strict := fs.Bool("require-matched", false, "exit 1 unless every operation matches and no extra trails exist")
	var pinned string
	fs.Func("inventory-sha256", "independently recorded lowercase digest of the entire inventory file", func(v string) error {
		b, err := hex.DecodeString(v)
		if err != nil || len(b) != sha256.Size || hex.EncodeToString(b) != v || pinned != "" {
			return errors.New("supply one lowercase SHA-256 digest")
		}
		pinned = v
		return nil
	})
	fs.Usage = func() {
		_, _ = fmt.Fprintln(stderr, "Usage: akashi-local receipt coverage --policy POLICY --inventory PLANS.jsonl --trails TRAILS.jsonl\nReports document coverage only. By default exit 0 means the report was generated.")
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if fs.NArg() != 0 || *policy == "" || *inventory == "" || *trails == "" {
		fs.Usage()
		return 2
	}
	report, err := coverageReport(*policy, *inventory, *trails, pinned)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "Cannot report coverage:", err)
		return 1
	}
	if err := json.NewEncoder(stdout).Encode(report); err != nil {
		_, _ = fmt.Fprintln(stderr, "Cannot write coverage report.")
		return 1
	}
	if *strict && (report.Counts["matched"] != report.Operations || report.UnmatchedTrails != 0) {
		_, _ = fmt.Fprintln(stderr, "Coverage requires every operation to match with no extra trails.")
		return 1
	}
	return 0
}

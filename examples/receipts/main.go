// Command receipts demonstrates an executor that owns its own state.
// All keys and data are synthetic. Run it from the repository root with
// go run ./examples/receipts NEW_DIRECTORY.
package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"time"

	"github.com/google/uuid"

	"github.com/ashita-ai/akashi/internal/model"
	"github.com/ashita-ai/akashi/internal/storage"
	"github.com/ashita-ai/akashi/internal/storage/sqlite"
	"github.com/ashita-ai/akashi/receipt"
)

const operation = "Archive the eligible volumes on shelf 3.\n"

func main() {
	if len(os.Args) != 2 {
		fmt.Fprintln(os.Stderr, "Usage: go run ./examples/receipts NEW_DIRECTORY")
		os.Exit(2)
	}
	if err := demo(context.Background(), os.Args[1]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

// Only the example holds all four role keys in one process.
func demoKeys() (receipt.Policy, [4]ed25519.PrivateKey, error) {
	p := receipt.Policy{Scope: receipt.Scope{Project: "library", AgentID: "catalog", Action: "archive", Resource: "shelf/3"}, MaxSeconds: 600}
	var keys [4]ed25519.PrivateKey
	for i, dst := range []*ed25519.PublicKey{&p.Requester, &p.Approver, &p.Executor, &p.Observer} {
		pub, priv, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			return p, keys, err
		}
		*dst, keys[i] = pub, priv
	}
	return p, keys, nil
}

func demo(ctx context.Context, dir string) error {
	if err := os.Mkdir(dir, 0700); err != nil {
		return err
	}
	p, keys, err := demoKeys()
	if err != nil {
		return err
	}
	db, err := sqlite.New(ctx, filepath.Join(dir, "local.db"), slog.Default())
	if err != nil {
		return err
	}
	defer db.Close(ctx)
	_, d, err := db.CreateTraceTx(ctx, storage.CreateTraceParams{OrgID: uuid.Nil, AgentID: p.Scope.AgentID,
		Decision: model.Decision{Project: &p.Scope.Project, DecisionType: "archive", Outcome: operation, Confidence: .8}})
	if err != nil {
		return err
	}
	state := []byte("A,C\n")
	expected := []byte("Shelf 3 archive contains A,C\n")
	plan := receipt.Plan{ExpectedObservationSHA256: receipt.Digest(expected), Scope: p.Scope, RequestID: uuid.New(), DecisionID: d.ID, ContentHash: d.ContentHash,
		RolesSHA256: p.RolesDigest(), OperationSHA256: receipt.Digest([]byte(operation)), StateSHA256: receipt.Digest(state)}
	// The four keys exist in one process for the demo only. A real approver
	// authenticates the requester and inspects the operation independently.
	now := time.Now()
	intent, err := receipt.Request(plan, now.Unix(), keys[0])
	if err != nil {
		return err
	}
	if err := receipt.VerifyRequest(p, plan, intent, now); err != nil {
		return err
	}
	grant, err := receipt.Approve(intent, now.Unix(), now.Unix()+p.MaxSeconds, keys[1])
	if err != nil {
		return err
	}

	path := filepath.Join(dir, "target.db")
	target, err := openShelf(path)
	if err != nil {
		return err
	}
	defer func() { _ = target.Close() }()
	if err := initShelf(ctx, target); err != nil {
		return err
	}
	if err := apply(ctx, target, p, plan, grant, keys[2]); err == nil {
		return errors.New("unexpected acceptance of changed state")
	}
	fmt.Println("Same count, different volumes. Refused.")
	if _, err := target.ExecContext(ctx, "UPDATE shelf SET eligible=? WHERE id=3", string(state)); err != nil {
		return err
	}
	if err := apply(ctx, target, p, plan, grant, keys[2]); err != nil {
		return err
	}
	if err := target.Close(); err != nil {
		return err
	}

	// Simulate losing the acknowledgement. A new connection has no memory
	// of the previous call and can still recover the committed report.
	reopened, err := openShelf(path)
	if err != nil {
		return err
	}
	defer func() { _ = reopened.Close() }()
	if err := apply(ctx, reopened, p, plan, grant, keys[2]); !errors.Is(err, errConsumed) {
		return errors.New("expected replay refusal")
	}
	fmt.Println("Archived A and C once. Refused replay after reopening the database.")
	var report, output []byte
	if err := reopened.QueryRowContext(ctx, "SELECT execution,output FROM applied WHERE request_id=?", plan.RequestID.String()).Scan(&report, &output); err != nil {
		return err
	}
	e, err := receipt.Decode[receipt.Execution](bytes.NewReader(report))
	if err != nil {
		return err
	}
	if err := receipt.VerifyExecution(p, plan, e, time.Now()); err != nil {
		return err
	}
	if receipt.Digest(output) != e.OutputSHA256 {
		return errors.New("changed execution evidence")
	}
	var archived string
	if err := reopened.QueryRowContext(ctx, "SELECT archived FROM shelf WHERE id=3").Scan(&archived); err != nil {
		return err
	}
	observed := []byte("Shelf 3 archive contains " + archived)
	if archived != string(state) {
		return errors.New("unexpected archive contents")
	}
	trail, err := receipt.Observe(e, time.Now().Unix(), receipt.Digest(observed), keys[3])
	if err != nil {
		return err
	}
	if err := receipt.RequireApplied(p, plan, trail, time.Now()); err != nil {
		return err
	}
	files := map[string][]byte{"expected": expected, "operation": []byte(operation), "state": state, "output": output, "observation": observed,
		"request.id": []byte(plan.RequestID.String()), "decision.id": []byte(plan.DecisionID.String())}
	for name, v := range map[string]any{"policy": p, "plan": plan, "grant": grant, "trail": trail} {
		b, err := json.MarshalIndent(v, "", "  ")
		if err != nil {
			return err
		}
		files[name+".json"] = append(b, '\n')
	}
	// This synthetic executor has a single committed request. In a live
	// system export the entire execution ledger, including missing reports.
	for name, v := range map[string]any{"inventory": plan, "trails": trail} {
		b, err := json.Marshal(v)
		if err != nil {
			return err
		}
		files[name+".jsonl"] = append(b, '\n')
	}
	for name, b := range files {
		if err := os.WriteFile(filepath.Join(dir, name), b, 0600); err != nil {
			return err
		}
	}
	fmt.Println("Verified the execution and observation. Public demo files are ready.")
	return nil
}

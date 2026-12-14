// Command export-conflict-study freezes project-scoped study inputs.
// It uses an operator's read-only database role, never an API user's credentials.
package main

import (
	"context"
	_ "embed"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

//go:embed snapshot.sql
var snapshotSQL string

type options struct {
	org        uuid.UUID
	projects   []string
	historical bool
	topK       int
	floor      float64
}

func main() {
	org := flag.String("org", "", "required organization UUID")
	projects := flag.String("projects", "", "required comma-separated authorized project names")
	out := flag.String("out", "", "new private JSON file")
	history := flag.Bool("historical", false, "only blind gold pairs, including retired historical decisions")
	k := flag.Int("k", 20, "previous semantic neighbors per decision")
	floor := flag.Float64("floor", 0.70, "minimum cosine similarity")
	flag.Parse()
	id, err := uuid.Parse(*org)
	if err != nil || *out == "" || *projects == "" {
		flag.Usage()
		os.Exit(2)
	}
	cfg := options{id, strings.Split(*projects, ","), *history, *k, *floor}
	if err := run(cfg, *out); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(cfg options, output string) error {
	dsn := os.Getenv("AKASHI_DB_DSN")
	if dsn == "" {
		return errors.New("set AKASHI_DB_DSN to an authorized read-only role")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		return errors.New("could not connect to the study database")
	}
	defer func() { _ = conn.Close(context.Background()) }()
	body, err := snapshot(ctx, conn, cfg)
	if err != nil {
		return err
	}
	f, err := os.OpenFile(filepath.Clean(output), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	_, writeErr := f.Write(body)
	closeErr := f.Close()
	if err := errors.Join(writeErr, closeErr); err != nil {
		_ = os.Remove(output)
		return err
	}
	return nil
}

func snapshot(ctx context.Context, conn *pgx.Conn, cfg options) ([]byte, error) {
	if len(cfg.projects) == 0 || cfg.topK < 1 || cfg.topK > 1000 || !(cfg.floor >= 0 && cfg.floor <= 1) {
		return nil, errors.New("specify projects, k in [1,1000] and floor in [0,1]")
	}
	for _, p := range cfg.projects {
		if strings.TrimSpace(p) == "" || p == "*" {
			return nil, errors.New("each project must be named explicitly")
		}
	}
	tx, err := conn.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	// Avoid an unbounded all-pairs operation on a large deployment.
	if !cfg.historical {
		var n int
		err = tx.QueryRow(ctx, `SELECT count(*) FROM decisions WHERE org_id=$1 AND project=ANY($2)
      AND valid_to IS NULL AND outcome <> '[erased]'`, cfg.org, cfg.projects).Scan(&n)
		if err != nil {
			return nil, err
		}
		if n > 2000 {
			return nil, errors.New("more than 2000 active decisions, select smaller test projects")
		}
	}
	var body []byte
	err = tx.QueryRow(ctx, snapshotSQL, cfg.org, cfg.projects, cfg.historical, cfg.topK, cfg.floor).Scan(&body)
	if err != nil {
		return nil, fmt.Errorf("study snapshot: %w", err)
	}
	return body, nil
}

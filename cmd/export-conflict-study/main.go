// Command export-conflict-study freezes project-scoped study inputs.
// It uses an operator's read-only database role, never an API user's credentials.
package main

import (
	"context"
	_ "embed"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/ashita-ai/akashi/internal/storage"
)

//go:embed snapshot.sql
var snapshotTemplate string

// Export exactly the comparison keys the live join uses, keeping raw values private.
var snapshotSQL = strings.Replace(snapshotTemplate, "{{binding_value_key}}", storage.BindingComparisonKeySQL, 1)

type options struct {
	org        uuid.UUID
	projects   []string
	historical bool
	topK       int
	floor      float64
}

func main() {
	os.Exit(command(os.Args[1:], os.Stderr))
}

func command(args []string, stderr io.Writer) int {
	flags := flag.NewFlagSet("export-conflict-study", flag.ContinueOnError)
	flags.SetOutput(stderr)
	org := flags.String("org", "", "required organization UUID")
	projects := flags.String("projects", "", "required comma-separated authorized project names")
	out := flags.String("out", "", "new private JSON file")
	history := flags.Bool("historical", false, "only blind gold pairs, including retired historical decisions")
	k := flags.Int("k", 20, "previous semantic neighbors per decision")
	floor := flags.Float64("floor", 0.70, "minimum cosine similarity")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	id, err := uuid.Parse(*org)
	if err != nil || strings.TrimSpace(*out) == "" || flags.NArg() != 0 {
		flags.Usage()
		return 2
	}
	names := strings.Split(*projects, ",")
	for i, name := range names {
		names[i] = strings.TrimSpace(name)
	}
	cfg := options{id, names, *history, *k, *floor}
	if err := cfg.validate(); err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return 2
	}
	if err := run(cfg, *out); err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return 1
	}
	return 0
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

func (cfg options) validate() error {
	if len(cfg.projects) == 0 || cfg.topK < 1 || cfg.topK > 1000 || !(cfg.floor >= 0 && cfg.floor <= 1) {
		return errors.New("specify projects, k in [1,1000] and floor in [0,1]")
	}
	for _, p := range cfg.projects {
		if p == "" || p == "*" || p != strings.TrimSpace(p) {
			return errors.New("each project must be named explicitly")
		}
	}
	return nil
}

func snapshot(ctx context.Context, conn *pgx.Conn, cfg options) ([]byte, error) {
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

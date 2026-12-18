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

//go:embed queue.sql
var queueSQL string

// Export exactly the comparison keys the live join uses, keeping raw values private.
var snapshotSQL = strings.Replace(snapshotTemplate, "{{binding_value_key}}", storage.BindingComparisonKeySQL, 1)

type options struct {
	org        uuid.UUID
	projects   []string
	historical bool
	topK       int
	floor      float64
	queue      *queueWindow
}

type queueWindow struct {
	start, end time.Time
	seed       string
	target     int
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
	from := flags.String("queue-from", "", "first detection, inclusive (RFC3339)")
	until := flags.String("queue-until", "", "first detection, exclusive (RFC3339)")
	seed := flags.String("queue-seed", "", "preselected random seed for a recorded-pair audit")
	size := flags.Int("queue-size", 200, "maximum recorded pairs to review (1–2000)")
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
	cfg := options{org: id, projects: names, historical: *history, topK: *k, floor: *floor}
	var audit, replay bool
	flags.Visit(func(f *flag.Flag) {
		if strings.HasPrefix(f.Name, "queue-") {
			audit = true
		}
		if f.Name == "k" || f.Name == "floor" {
			replay = true
		}
	})
	if audit {
		start, e1 := time.Parse(time.RFC3339, *from)
		end, e2 := time.Parse(time.RFC3339, *until)
		if replay || cfg.historical || e1 != nil || e2 != nil || !start.Before(end) ||
			start.Nanosecond()%1000 != 0 || end.Nanosecond()%1000 != 0 || strings.TrimSpace(*seed) == "" || *size < 1 || *size > 2000 {
			_, _ = fmt.Fprintln(stderr, "queue audit needs -queue-from before -queue-until (RFC3339, microsecond precision), -queue-seed and size 1–2000, without replay or historical flags")
			return 2
		}
		cfg.queue = &queueWindow{start, end, *seed, *size}
	}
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
	if q := cfg.queue; q != nil {
		var frozen time.Time
		if err := tx.QueryRow(ctx, "SELECT transaction_timestamp()").Scan(&frozen); err != nil {
			return nil, err
		}
		if q.end.After(frozen) {
			return nil, errors.New("queue audit interval has not ended")
		}
		var body []byte
		err := tx.QueryRow(ctx, queueSQL, cfg.org, cfg.projects, q.start, q.end, q.seed, q.target).Scan(&body)
		if err != nil {
			return nil, fmt.Errorf("queue snapshot: %w", err)
		}
		return body, nil
	}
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

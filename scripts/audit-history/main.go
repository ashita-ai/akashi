//go:build !lite

// Command audit-history writes a private JSON Lines report to stdout.
// It never rewrites decisions or changes the hashes it checks.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"log/slog"
	"os"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/ashita-ai/akashi/internal/storage"
	"github.com/ashita-ai/akashi/internal/storage/sqlite"
)

func main() {
	if err := run(os.Args[1:], os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(args []string, out io.Writer) error {
	flags := flag.NewFlagSet("audit-history", flag.ContinueOnError)
	flags.SetOutput(io.Discard) // main reports errors once.
	id := flags.String("org", "", "organization UUID (required)")
	var local string
	flags.Func("sqlite", "read an existing local SQLite `path` instead of PostgreSQL", func(path string) error {
		if strings.TrimSpace(path) == "" {
			return fmt.Errorf("SQLite path must not be empty")
		}
		local = path
		return nil
	})
	if err := flags.Parse(args); err != nil {
		if err == flag.ErrHelp {
			flags.SetOutput(out)
			flags.Usage()
			return nil
		}
		return err
	}
	org, err := uuid.Parse(*id)
	if err != nil || flags.NArg() != 0 {
		return fmt.Errorf("provide -org with one organization UUID")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	writer := json.NewEncoder(out)
	count := 0
	emit := func(item storage.HistoryScore) error {
		if err := writer.Encode(item); err != nil {
			return err
		}
		count++
		return nil
	}
	if local != "" {
		db, e := sqlite.OpenReadOnly(ctx, local, slog.Default())
		if e != nil {
			return e
		}
		// Slow output must not pin the SQLite WAL. Keep only the report
		// rows in memory and release the snapshot before the first write.
		var scores []storage.HistoryScore
		err = db.HistoryScores(ctx, org, func(item storage.HistoryScore) error {
			scores = append(scores, item)
			return nil
		})
		db.Close(ctx)
		if err != nil {
			return fmt.Errorf("read local history: %w", err)
		}
		for _, item := range scores {
			if err = emit(item); err != nil {
				break
			}
		}
	} else {
		dsn := os.Getenv("DATABASE_URL")
		if dsn == "" {
			return fmt.Errorf("DATABASE_URL or -sqlite is required")
		}
		cfg, e := pgx.ParseConfig(dsn)
		if e != nil {
			return fmt.Errorf("invalid DATABASE_URL")
		}
		cfg.RuntimeParams["default_transaction_read_only"] = "on"
		conn, e := pgx.ConnectConfig(ctx, cfg)
		if e != nil {
			return fmt.Errorf("could not connect to PostgreSQL")
		}
		defer func() { _ = conn.Close(context.Background()) }()
		err = storage.HistoryScores(ctx, conn, org, emit)
	}
	if err != nil {
		return fmt.Errorf("incomplete report after %d decisions: %w", count, err)
	}
	if count == 0 {
		return fmt.Errorf("no readable decisions for this organization")
	}
	log.Printf("reported %d decisions", count)
	return nil
}

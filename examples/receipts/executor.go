package main

import (
	"context"
	"crypto/ed25519"
	"database/sql"
	"encoding/json"
	"errors"
	"net/url"
	"path/filepath"
	"time"

	_ "modernc.org/sqlite"

	"github.com/ashita-ai/akashi/receipt"
)

var errConsumed = errors.New("request already consumed")

// This is an application database owned by the example executor. Its
// transactions never touch the Akashi database. BEGIN IMMEDIATE serializes
// writers before they inspect the target state.
func openShelf(path string) (*sql.DB, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	u := url.URL{Scheme: "file", Path: filepath.ToSlash(abs), RawQuery: "_txlock=immediate&_pragma=busy_timeout(5000)"}
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(4)
	return db, nil
}

func initShelf(ctx context.Context, db *sql.DB) error {
	_, err := db.ExecContext(ctx, `
        CREATE TABLE shelf(id INTEGER PRIMARY KEY, eligible TEXT NOT NULL, archived TEXT NOT NULL);
        INSERT INTO shelf VALUES(3,'B,C' || char(10),'');
        CREATE TABLE applied(request_id TEXT PRIMARY KEY, execution BLOB NOT NULL, output BLOB NOT NULL);`)
	return err
}

// apply commits the change, consumption record and signed report together.
// Recover the report from applied after a lost acknowledgement. Never send
// a signed success to another system before the transaction commits.
func apply(ctx context.Context, db *sql.DB, p receipt.Policy, expected receipt.Plan, g receipt.Grant, key ed25519.PrivateKey) error {
	if p.Scope.Resource != "shelf/3" || p.Scope.Action != "archive" {
		return errors.New("unsupported operation")
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	id := expected.RequestID.String()
	var used bool
	if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM applied WHERE request_id=?)", id).Scan(&used); err != nil {
		return err
	}
	if used {
		return errConsumed
	}
	var eligible string
	if err := tx.QueryRowContext(ctx, "SELECT eligible FROM shelf WHERE id=3").Scan(&eligible); err != nil {
		return err
	}
	expected.StateSHA256 = receipt.Digest([]byte(eligible))
	expected.OperationSHA256 = receipt.Digest([]byte(operation))
	now := time.Now()
	if err := receipt.Check(p, expected, g, now); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "UPDATE shelf SET archived=archived || eligible, eligible='' WHERE id=3"); err != nil {
		return err
	}
	output := []byte("Archived: " + eligible)
	record, err := receipt.Record(g, now.Unix(), "applied", receipt.Digest(output), key)
	if err != nil {
		return err
	}
	if err := receipt.VerifyExecution(p, expected, record, time.Now()); err != nil {
		return err
	}
	report, err := json.Marshal(record)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO applied VALUES(?,?,?)", id, report, output); err != nil {
		return err
	}
	return tx.Commit()
}

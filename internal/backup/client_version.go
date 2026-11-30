package backup

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os/exec"
	"regexp"
	"strconv"
	"sync"
)

// ErrClientServerMismatch reports that the installed pg_restore belongs to a
// different PostgreSQL major version than the server a restore would target.
//
// The image ships exactly one client major (see the Dockerfile), and the
// mismatch does not fail politely: pg_restore 18 opens every session with
// `SET transaction_timeout = 0`, a parameter PostgreSQL 16 does not know, so a
// restore into a 16 server aborts after the caller has already committed to it.
// Checking first turns that late, cryptic failure into a clear refusal.
var ErrClientServerMismatch = errors.New("PostgreSQL client and server major versions differ")

// toolMajorRE takes the major from `pg_restore --version`, for example
// "pg_restore (PostgreSQL) 18.7" or a pre-release such as "19beta1".
var toolMajorRE = regexp.MustCompile(`\(PostgreSQL\)\s+(\d+)`)

func parseToolMajor(versionOutput string) (int, error) {
	m := toolMajorRE.FindStringSubmatch(versionOutput)
	if m == nil {
		return 0, fmt.Errorf("unrecognized pg_restore version output %q", versionOutput)
	}
	return strconv.Atoi(m[1])
}

// Only a successful lookup is cached: the installed binary cannot change under
// a running process, but a transient launch failure must stay retryable rather
// than block every later restore until a restart.
var (
	clientMajorMu  sync.Mutex
	clientMajorVal int
)

func clientMajor() (int, error) {
	clientMajorMu.Lock()
	defer clientMajorMu.Unlock()
	if clientMajorVal != 0 {
		return clientMajorVal, nil
	}
	out, err := exec.Command("pg_restore", "--version").Output() // #nosec G204 -- fixed executable and argument
	if err != nil {
		return 0, fmt.Errorf("pg_restore --version: %w", err)
	}
	major, err := parseToolMajor(string(out))
	if err != nil {
		return 0, err
	}
	clientMajorVal = major
	return major, nil
}

// serverMajor asks the target server for its version number (160015 → 16).
func serverMajor(ctx context.Context, dbURL string) (int, error) {
	db, err := sql.Open("pgx", dbURL)
	if err != nil {
		return 0, err
	}
	defer db.Close()
	var num int
	if err := db.QueryRowContext(ctx, `SHOW server_version_num`).Scan(&num); err != nil {
		return 0, err
	}
	return num / 10000, nil
}

// checkMajors is the pure comparison, separated for tests.
func checkMajors(client, server int) error {
	if client == server {
		return nil
	}
	return fmt.Errorf("%w: pg_restore %d, Server %d — Wiederherstellung abgelehnt, "+
		"es wurde nichts verändert. Server und Image müssen dieselbe PostgreSQL-Hauptversion "+
		"verwenden, siehe docs/upgrade-validation.md", ErrClientServerMismatch, client, server)
}

// CheckRestoreClient refuses a restore whose target server major differs from
// the installed pg_restore. It touches nothing and is cheap, so callers run it
// BEFORE any side effect — maintenance mode, a scratch database, a staged file.
func (s *Service) CheckRestoreClient(ctx context.Context, targetURL string) error {
	client, err := clientMajor()
	if err != nil {
		return err
	}
	server, err := serverMajor(ctx, targetURL)
	if err != nil {
		return fmt.Errorf("server version check: %w", err)
	}
	return checkMajors(client, server)
}

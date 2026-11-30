package backup

import (
	"context"
	"errors"
	"os/exec"
	"testing"
)

func TestParseToolMajor(t *testing.T) {
	for in, want := range map[string]int{
		"pg_restore (PostgreSQL) 18.7\n":  18,
		"pg_restore (PostgreSQL) 16.15":   16,
		"pg_restore (PostgreSQL) 19beta1": 19,
	} {
		got, err := parseToolMajor(in)
		if err != nil || got != want {
			t.Errorf("parseToolMajor(%q) = %d, %v; want %d", in, got, err, want)
		}
	}
	if _, err := parseToolMajor("something else"); err == nil {
		t.Error("unrecognized output must be an error, not a guessed version")
	}
}

// The version probe must honor the caller's deadline (a rehearsal or GUI
// restore holds a work lease while it waits). A canceled context is refused
// before any process starts; exec reports a missing binary first, though.
func TestClientMajorHonorsCancellation(t *testing.T) {
	if _, err := exec.LookPath("pg_restore"); err != nil {
		t.Skip("pg_restore not installed")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := clientMajor(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("clientMajor(canceled) err = %v, want context.Canceled", err)
	}
}

// The mismatch that motivated the guard: pg_restore 18 against a PostgreSQL 16
// server dies on `SET transaction_timeout`. Any differing major is refused; the
// image documents that client and server majors must match.
func TestCheckMajors(t *testing.T) {
	if err := checkMajors(18, 18); err != nil {
		t.Fatalf("matching majors refused: %v", err)
	}
	for _, c := range [][2]int{{18, 16}, {16, 18}} {
		err := checkMajors(c[0], c[1])
		if !errors.Is(err, ErrClientServerMismatch) {
			t.Errorf("client %d / server %d: err = %v, want ErrClientServerMismatch", c[0], c[1], err)
		}
	}
}

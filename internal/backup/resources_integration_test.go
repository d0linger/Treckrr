//go:build integration

package backup_test

import (
	"cmp"
	"context"
	"errors"
	"net"
	"net/url"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/d0linger/treckrr/internal/backup"
	"github.com/d0linger/treckrr/internal/db"
)

// TestWorkStopsWhenClusterLeaseIsLostIntegration pins the cross-process lease:
// the advisory lock dies with its session, and another process may take it
// at once. The admitted work must then be canceled and refuse nested work,
// instead of running beside the new holder (Codex audit 2026-11,
// backup-work-lease-loss-overlap).
func TestWorkStopsWhenClusterLeaseIsLostIntegration(t *testing.T) {
	url := os.Getenv("TEST_DATABASE_URL")
	if url == "" {
		t.Skip("TEST_DATABASE_URL not set; skipping DB integration test")
	}
	poolA, err := db.Connect(context.Background(), url)
	if err != nil {
		t.Fatal(err)
	}
	defer poolA.Close()
	poolB, err := db.Connect(context.Background(), url)
	if err != nil {
		t.Fatal(err)
	}
	defer poolB.Close()
	serviceA := backup.New(backup.Options{}, poolA)
	serviceB := backup.New(backup.Options{}, poolB)

	workCtx, releaseA, err := serviceA.AcquireWork(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer releaseA()
	if _, _, err := serviceB.AcquireWork(t.Context()); !errors.Is(err, backup.ErrBusy) {
		t.Fatalf("second process while the lease is held = %v, want ErrBusy", err)
	}
	const leaseKey int64 = 472019260911
	var pid int
	if err := poolB.QueryRowContext(t.Context(), `
		SELECT pid FROM pg_locks
		 WHERE locktype='advisory' AND mode='ExclusiveLock' AND granted
		   AND database=(SELECT oid FROM pg_database WHERE datname=current_database())
		   AND classid=($1::bigint >> 32)::oid AND objid=($1::bigint & 4294967295)::oid
		 LIMIT 1`, leaseKey).Scan(&pid); err != nil {
		t.Fatal(err)
	}
	var terminated bool
	if err := poolB.QueryRowContext(t.Context(), `SELECT pg_terminate_backend($1)`, pid).Scan(&terminated); err != nil || !terminated {
		t.Fatalf("terminate lease backend: terminated=%v err=%v", terminated, err)
	}

	select {
	case <-workCtx.Done():
	case <-time.After(30 * time.Second):
		t.Fatal("admitted work kept running after its lease session ended")
	}
	if cause := context.Cause(workCtx); !errors.Is(cause, backup.ErrWorkLeaseLost) {
		t.Fatalf("cancel cause = %v, want ErrWorkLeaseLost", cause)
	}
	if _, _, err := serviceA.AcquireWork(workCtx); err == nil {
		t.Fatal("nested work was admitted on a lost lease")
	}
	releaseA()
	_, releaseB, err := serviceB.AcquireWork(t.Context())
	if err != nil {
		t.Fatalf("second process after the lost lease: %v", err)
	}
	releaseB()
	_, releaseAgain, err := serviceA.AcquireWork(t.Context())
	if err != nil {
		t.Fatalf("first process after release: %v", err)
	}
	releaseAgain()
}

// TestReleaseDoesNotWaitForHangingProbeIntegration: when the database stops
// answering, the end of the work frees the next operation after a short wait,
// not after the long timeout of the ping.
func TestReleaseDoesNotWaitForHangingProbeIntegration(t *testing.T) {
	dburl, err := url.Parse(os.Getenv("TEST_DATABASE_URL"))
	if err != nil || dburl.Host == "" {
		t.Skip("TEST_DATABASE_URL not set; skipping DB integration test")
	}
	proxy, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer proxy.Close()
	var silent atomic.Bool // the proxy swallows what the database answers
	swallowed := make(chan struct{}, 1)
	database := net.JoinHostPort(dburl.Hostname(), cmp.Or(dburl.Port(), "5432"))
	go func() {
		for {
			client, err := proxy.Accept()
			if err != nil {
				return
			}
			server, err := net.Dial("tcp", database) //nolint:gosec // G704: the test database
			if err != nil {
				_ = client.Close()
				return
			}
			pipe := func(to, from net.Conn, answers bool) {
				defer to.Close()
				buf := make([]byte, 4096)
				for {
					n, err := from.Read(buf)
					if err != nil {
						return
					}
					if answers && silent.Load() {
						select {
						case swallowed <- struct{}{}:
						default:
						}
						continue
					}
					if _, err := to.Write(buf[:n]); err != nil {
						return
					}
				}
			}
			go pipe(server, client, false)
			go pipe(client, server, true)
		}
	}()
	dburl.Host = proxy.Addr().String()
	pool, err := db.Connect(t.Context(), dburl.String())
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	workCtx, release, err := backup.New(backup.Options{}, pool).AcquireWork(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	silent.Store(true)
	select {
	case <-swallowed: // the answer to a ping, which now hangs
	case <-time.After(30 * time.Second):
		t.Fatal("no ping was sent")
	}
	started := time.Now()
	release()
	if took := time.Since(started); took < time.Second || took > 5*time.Second {
		t.Errorf("release took %s, want about two seconds", took)
	}
	if cause := context.Cause(workCtx); errors.Is(cause, backup.ErrWorkLeaseLost) {
		t.Errorf("finished work was reported as canceled: %v", cause)
	}
}

//go:build integration

package db

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
)

// endingConnector ends the request as soon as the server has answered a query.
type endingConnector struct {
	driver.Connector
	end func()
}

func (c endingConnector) Connect(ctx context.Context) (driver.Conn, error) {
	conn, err := c.Connector.Connect(ctx)
	if err != nil {
		return nil, err
	}
	return endingConn{conn.(*stdlib.Conn), c.end}, nil
}

type endingConn struct {
	*stdlib.Conn
	end func()
}

func (c endingConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	rows, err := c.Conn.QueryContext(ctx, query, args)
	c.end()
	return slowRows{rows}, err
}

// slowRows leaves the pool time to notice that the request has ended.
type slowRows struct{ driver.Rows }

func (r slowRows) Next(dest []driver.Value) error {
	time.Sleep(100 * time.Millisecond)
	return r.Rows.Next(dest)
}

// TestTryLockIntegration: one session at a time has the lock. A request that ends
// when the server has just granted it must not leave it behind in the pool.
func TestTryLockIntegration(t *testing.T) {
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL is not set")
	}
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	const key = int64(472019261226)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	ending := sql.OpenDB(endingConnector{stdlib.GetConnector(*cfg), cancel})
	defer ending.Close()
	if conn, err := TryLock(ctx, ending, key); !errors.Is(err, context.Canceled) {
		t.Fatalf("lock of an ended request: %v, %v", conn, err)
	}

	pool, err := Connect(t.Context(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	locked := func() (is bool) {
		t.Helper()
		if err := pool.QueryRowContext(t.Context(), `SELECT EXISTS (SELECT 1 FROM pg_locks l JOIN pg_database d ON d.oid=l.database
			WHERE d.datname=current_database() AND l.locktype='advisory' AND (l.classid::bigint<<32)+l.objid::bigint=$1 AND l.granted)`, key).Scan(&is); err != nil {
			t.Fatal(err)
		}
		return is
	}
	for range 100 { // the server takes a moment to notice that the session is gone
		if !locked() {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if locked() {
		t.Fatal("the ended request still has the lock")
	}
	conn, err := TryLock(t.Context(), pool, key)
	if conn == nil || err != nil || !locked() {
		t.Fatalf("the free lock was not given: %v", err)
	}
	if second, err := TryLock(t.Context(), pool, key); second != nil || err != nil {
		t.Errorf("the lock was given twice: %v", err)
	}
	if err := Unlock(conn, key); err != nil || locked() {
		t.Errorf("the lock was not given back: %v", err)
	}
}

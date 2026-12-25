package db

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"time"
)

// TryLock takes the session-scoped advisory lock key on a connection of its own.
// It returns nil while another session has the lock. Unlock gives it back.
func TryLock(ctx context.Context, pool *sql.DB, key int64) (*sql.Conn, error) {
	conn, err := pool.Conn(ctx)
	if err != nil {
		return nil, err
	}
	var free bool
	if err := conn.QueryRowContext(ctx, `SELECT pg_try_advisory_lock($1)`, key).Scan(&free); err != nil {
		// If the request ends right after the server granted the lock, the session
		// has it all the same and would keep it in the pool.
		endSession(conn)
		return nil, err
	}
	if !free {
		return nil, conn.Close()
	}
	return conn, nil
}

// Unlock gives back a lock of TryLock and its connection.
func Unlock(conn *sql.Conn, key int64) error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := conn.ExecContext(ctx, `SELECT pg_advisory_unlock($1)`, key); err != nil {
		endSession(conn)
		return err
	}
	return conn.Close()
}

// endSession closes a connection that may still have a lock instead of returning
// it to the pool.
func endSession(conn *sql.Conn) {
	_ = conn.Raw(func(any) error { return driver.ErrBadConn })
	_ = conn.Close()
}

package backup

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os/exec"
	"strings"
)

// checkRestoreTarget verifies that pg_restore can clean the archived tables
// without dropping a foreign key owned by a newer table outside this archive.
// In that case recover into an empty database and retain the original for rollback.
func checkRestoreTarget(ctx context.Context, toc, targetURL string) error {
	target, err := sql.Open("pgx", targetURL)
	if err != nil {
		return err
	}
	defer target.Close()
	var tables []string
	for line := range strings.SplitSeq(toc, "\n") {
		f := strings.Fields(line)
		if len(f) >= 7 && f[3] == "TABLE" && f[4] == "public" {
			tables = append(tables, f[5])
		}
	}
	var name string
	err = target.QueryRowContext(ctx, `SELECT child.relname FROM pg_constraint fk
		JOIN pg_class child ON child.oid=fk.conrelid
		JOIN pg_class parent ON parent.oid=fk.confrelid
		WHERE fk.contype='f' AND parent.relnamespace='public'::regnamespace
		  AND parent.relname::text=ANY($1::text[])
		  AND (child.relnamespace<>'public'::regnamespace OR NOT child.relname::text=ANY($1::text[]))
		ORDER BY child.relname LIMIT 1`, tables).Scan(&name)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("check restore dependencies: %w", err)
	}
	return fmt.Errorf("die Tabelle %q benötigt das aktuelle Schema. Dieses Archiv mit restore --into-empty in einer leeren Datenbank wiederherstellen", name)
}

// Executed inside the transaction on the actual restore destination. Even an
// accidental DSN mismatch cannot check one database and restore over another.
const requireEmptyRestoreSQL = `DO $$ BEGIN
	IF EXISTS (
		SELECT 1 FROM pg_class c JOIN pg_namespace n ON n.oid=c.relnamespace
		WHERE n.nspname <> 'information_schema' AND n.nspname !~ '^pg_'
		UNION ALL SELECT 1 FROM pg_namespace WHERE nspname NOT IN ('public','information_schema') AND nspname !~ '^pg_'
		UNION ALL SELECT 1 FROM pg_proc WHERE pronamespace = 'public'::regnamespace
		UNION ALL SELECT 1 FROM pg_type WHERE typnamespace = 'public'::regnamespace
	) THEN
		RAISE EXCEPTION 'restore --into-empty requires a freshly created empty database';
	END IF;
END $$;
`

func restoreList(ctx context.Context, archive string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "pg_restore", "--list", archive) // #nosec G204 -- service-owned temporary file
	var out bytes.Buffer
	cmd.Stdout = &limitedWriter{w: &out, remaining: 16 << 20}
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("restore authentication filter: %w", err)
	}
	return excludeRestoredSessions(out.Bytes()), nil
}

func excludeRestoredSessions(toc []byte) []byte {
	lines := strings.Split(string(toc), "\n")
	for i, line := range lines {
		fields := strings.Fields(line)
		// <id>; <catalog oid> <object oid> TABLE DATA public <table> <owner>
		if len(fields) >= 7 && fields[3] == "TABLE" && fields[4] == "DATA" && fields[5] == "public" &&
			(fields[6] == "sessions" || fields[6] == "webauthn_ceremonies" || fields[6] == "calendar_feeds") {
			lines[i] = "; " + line
		}
	}
	return []byte(strings.Join(lines, "\n"))
}

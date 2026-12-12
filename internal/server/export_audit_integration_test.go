//go:build integration

package server

import (
	"fmt"
	"net/url"
	"testing"
)

// TestBulkExportsAreAuditedIntegration pins that every bulk download of
// customer or billing data leaves a row in the tamper-evident audit trail, so
// a full dump taken by a misused account shows up in the Protokoll.
func TestBulkExportsAreAuditedIntegration(t *testing.T) {
	e := newItEnv(t)
	yid := e.yearID64
	e.book(e.neighborID, "2026-03-01")
	e.postIssue(e.neighborID, url.Values{"year_id": {itoa64(yid)}})

	// Values are LIKE patterns for the audit detail: file name, and the row
	// count where the export knows it up front.
	exports := map[string]string{
		fmt.Sprintf("/export/year/%d", yid):                                    "treckrr\\_%.csv · % Einträge",
		fmt.Sprintf("/rechnungsjournal/export.xlsx?year=%d", yid):              "rechnungsjournal-%.xlsx · % Einträge",
		fmt.Sprintf("/rechnungsjournal/archiv.zip?year=%d", yid):               "belegarchiv-%.zip · % Einträge",
		fmt.Sprintf("/mahnwesen/export.csv?year=%d", yid):                      "treckrr\\_mahnwesen\\_%.csv",
		fmt.Sprintf("/stats/export.csv?year=%d", yid):                          "statistik-%.csv · % Einträge",
		fmt.Sprintf("/buchungen?year=%d&export=csv", yid):                      "treckrr\\_buchungen\\_%.csv",
		fmt.Sprintf("/neighbors/%d/settlement.csv?year=%d", e.neighborID, yid): "zahlungszuordnung-%.csv",
	}
	for path, detail := range exports {
		before := e.exportAudits("%")
		e.get(path)
		if got := e.exportAudits("%"); got != before+1 {
			t.Errorf("%s: %d new export audit rows, want 1", path, got-before)
		}
		if e.exportAudits(detail) == 0 {
			t.Errorf("%s: no export audit row whose detail matches %q", path, detail)
		}
	}
}

// exportAudits counts the export audit rows whose detail matches a LIKE pattern.
func (e *itEnv) exportAudits(pattern string) int {
	e.t.Helper()
	var n int
	if err := e.pool.QueryRowContext(e.ctx, `SELECT count(*) FROM audit_log
		WHERE action='export' AND entity='file' AND detail LIKE $1`, pattern).Scan(&n); err != nil {
		e.t.Fatal(err)
	}
	return n
}

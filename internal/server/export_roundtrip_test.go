package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/d0linger/treckrr/internal/models"
)

// TestBookingExportImportsUnchanged: quantity and unit price are the factors of
// the amount. Exported in cents, a re-import would calculate another total.
func TestBookingExportImportsUnchanged(t *testing.T) {
	entry := models.Entry{
		NeighborID: 7, Date: time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC), TaskLabel: "Mähen", Unit: "ha",
		Quantity: decimal.RequireFromString("2.345"), UnitPrice: decimal.RequireFromString("0.1250"),
		Cost: decimal.RequireFromString("0.29"),
	}
	rr := httptest.NewRecorder()
	testServer().writeExport(rr, httptest.NewRequest(http.MethodGet, "/export", nil), "test",
		entriesTable("Buchungen", []models.Entry{entry}, map[int64]string{7: "Max Mustermann"}))
	body := strings.TrimPrefix(rr.Body.String(), "\uFEFF")
	if !strings.Contains(body, ";2,345;0,125;0,29;") {
		t.Fatalf("export rounds quantity or unit price:\n%s", body)
	}
	rows, err := parseImportCSV(body, testMembers())
	if err != nil || len(rows) == 0 || !rows[0].OK() {
		t.Fatalf("re-import = %+v, %v", rows, err)
	}
	if got := importEntry(rows[0], 1, "t"); !got.Quantity.Equal(entry.Quantity) || !got.UnitPrice.Equal(entry.UnitPrice) || !got.Cost.Equal(entry.Cost) {
		t.Fatalf("re-imported %s × %s = %s, want %s × %s = %s",
			got.Quantity, got.UnitPrice, got.Cost, entry.Quantity, entry.UnitPrice, entry.Cost)
	}
}

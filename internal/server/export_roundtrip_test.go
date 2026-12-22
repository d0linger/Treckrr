package server

import (
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/d0linger/treckrr/internal/models"
	"github.com/d0linger/treckrr/internal/xlsx"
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

// TestUnitPriceCellFormat: prices in whole cents keep the money format in the
// workbook, others show all their digits.
func TestUnitPriceCellFormat(t *testing.T) {
	cents, exact := decimal.NewFromInt(46), decimal.RequireFromString("0.125")
	if got := cellUnitPrice(cents); got.csv != "46,00" || !reflect.DeepEqual(got.cell, xlsx.Money(cents)) {
		t.Errorf("price in cents = %+v, want a money cell", got)
	}
	if got := cellUnitPrice(exact); got.csv != "0,125" || !reflect.DeepEqual(got.cell, xlsx.Number(exact)) {
		t.Errorf("exact price = %+v, want an unrounded number", got)
	}
}

//go:build integration

package server

import (
	"fmt"
	"html"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/d0linger/treckrr/internal/models"
)

// TestRateListRoundTripIntegration exports the environment's basis, edits one
// rate and adds a machine, previews the import against the original, and
// commits it: a new basis carries the edited values and the rig, while the
// original basis is left untouched.
func TestRateListRoundTripIntegration(t *testing.T) {
	e := newItEnv(t)
	csvText := e.get(fmt.Sprintf("/bases/%d/export.csv", e.baseID64))
	if !strings.HasPrefix(csvText, "\xef\xbb\xbfArt;Kennung;Name;PS;") {
		t.Fatalf("export header: %q", csvText[:min(len(csvText), 60)])
	}
	for _, want := range []string{"Belastungsstufe;;it-mittel;;0,36;", "Traktor;IT-T1;IT-Traktor;100;", "Maschine;;IT-Maschine;;;2;5;IT;0;ja"} {
		if !strings.Contains(csvText, want) {
			t.Fatalf("export lacks %q:\n%s", want, csvText)
		}
	}
	edited := strings.Replace(csvText, "it-mittel;;0,36;", "it-mittel;;0,4;", 1) + "Maschine;;IT-Schwader;;;4;2,5;IT;;ja\r\n"

	// The base forms accept "gültig ab" years up to 3000, below this package's
	// year band, so the imported basis gets its own year and explicit cleanup.
	const importYear = 2999
	importName := "IT-Import " + e.uname
	t.Cleanup(func() {
		if _, err := e.pool.ExecContext(e.ctx, `DELETE FROM price_bases WHERE name=$1`, importName); err != nil {
			t.Errorf("cleanup imported basis: %v", err)
		}
	})
	query := fmt.Sprintf("?year=%d&source_base_id=%d&name=%s", importYear, e.baseID64, url.QueryEscape(importName))
	page := e.postMultipart("/bases/import/preview"+query, "liste.csv", []byte(edited))
	preview := html.UnescapeString(page)
	for _, want := range []string{"1 neu", "1 geändert", "2 unverändert", "Kosten je PS·h 0,36 → 0,4 (+11,1 %)", "IT-Schwader", "Grundlage 2999 anlegen"} {
		if !strings.Contains(preview, want) {
			t.Fatalf("preview lacks %q", want)
		}
	}

	broken := strings.Replace(edited, "IT-T1;IT-Traktor;100;", "IT-T1;IT-Traktor;0;", 1)
	if page := e.postMultipart("/bases/import/preview"+query, "liste.csv", []byte(broken)); !strings.Contains(page, "PS fehlen") ||
		strings.Contains(page, `action="/bases/import"`) {
		t.Fatal("an invalid row must be reported and block the import")
	}

	bases, err := e.st.ListBases(e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	before := len(bases)
	e.post("/bases/import", rateImportForm(page))
	bases, err = e.st.ListBases(e.ctx)
	if err != nil || len(bases) != before+1 {
		t.Fatalf("bases %d → %d, err=%v", before, len(bases), err)
	}
	var newID int64
	for _, b := range bases {
		if b.Name == importName && b.Year == importYear {
			newID = b.ID
		}
	}
	if newID == 0 {
		t.Fatal("imported basis not found")
	}
	loads, _ := e.st.ListLoadLevels(e.ctx, newID)
	machines, _ := e.st.ListMachines(e.ctx, newID)
	gespanne, _ := e.st.ListGespanne(e.ctx, newID)
	if len(loads) != 1 || !loads[0].CostPerPS.Equal(decimal.RequireFromString("0.4")) {
		t.Fatalf("imported loads %+v", loads)
	}
	if len(machines) != 2 || len(gespanne) != 1 || gespanne[0].Name != "IT-Gespann" || len(gespanne[0].MachineIDs) != 1 {
		t.Fatalf("imported machines=%d gespanne=%+v", len(machines), gespanne)
	}
	original, _ := e.st.ListLoadLevels(e.ctx, e.baseID64)
	if len(original) != 1 || !original[0].CostPerPS.Equal(decimal.RequireFromString("0.36")) {
		t.Fatalf("original basis changed: %+v", original)
	}
	var audited int
	if err := e.pool.QueryRowContext(e.ctx, `SELECT count(*) FROM audit_log WHERE action='import' AND entity='base' AND entity_id=$1`,
		itoa64(newID)).Scan(&audited); err != nil || audited != 1 {
		t.Fatalf("import audit rows=%d err=%v", audited, err)
	}
}

// TestRateListPreviewOutdatedIntegration: the new basis takes over the surcharges,
// the billing rule and the rigs of the comparison basis. What changed after the
// preview came along unseen.
func TestRateListPreviewOutdatedIntegration(t *testing.T) {
	e := newItEnv(t)
	name := "IT-Veraltet " + e.uname
	t.Cleanup(func() { _, _ = e.pool.ExecContext(e.ctx, `DELETE FROM price_bases WHERE name=$1`, name) })
	form := rateImportForm(e.post("/bases/uplift/preview", url.Values{
		"source_base_id": {itoa64(e.baseID64)}, "year": {"2999"}, "name": {name}, "pct_load": {"10"}, "round": {"0.01"},
	}))
	created := func() (n int) {
		t.Helper()
		if err := e.pool.QueryRowContext(e.ctx, `SELECT count(*) FROM price_bases WHERE name=$1`, name).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	outdatedBy := func(change string) (text string) {
		t.Helper()
		page := e.post("/bases/import", form)
		if n := created(); n != 0 {
			t.Fatalf("a basis was created from the preview before %s", change)
		}
		form, text = rateImportForm(page), html.UnescapeString(page)
		if !strings.Contains(text, "seit der Vorschau geändert") {
			t.Errorf("the page does not mention %s", change)
		}
		return text
	}
	if err := e.st.SaveFuelAdjustment(e.ctx, &models.FuelAdjustment{BaseID: e.baseID64, Label: "Dieselzuschlag",
		EffectiveFrom: time.Date(2998, 10, 1, 0, 0, 0, 0, time.UTC), AmountPerH: decimal.RequireFromString("4.2")}); err != nil {
		t.Fatal(err)
	}
	if text := outdatedBy("the surcharge"); !strings.Contains(text, "Dieselzuschlag +4,20 €/h") {
		t.Error("the page does not show the current preview")
	}
	if err := e.st.UpdateBaseBillingRule(e.ctx, e.baseID64, decimal.RequireFromString("0.25"), decimal.NewFromInt(1)); err != nil {
		t.Fatal(err)
	}
	outdatedBy("the billing rule")
	if err := e.st.UpdateGespann(e.ctx, e.baseID64, e.gespannID, "IT-Gespann", &e.tractorID, &e.loadID, nil, 1); err != nil {
		t.Fatal(err)
	}
	outdatedBy("the rig")
	e.post("/bases/import", form)
	if n := created(); n != 1 {
		t.Errorf("%d bases were created from the current preview, want 1", n)
	}
}

package web

import (
	"strings"
	"testing"

	"github.com/shopspring/decimal"

	"github.com/d0linger/treckrr/internal/models"
)

// TestPricesSeparatesCatalogFromEditors keeps the everyday rate reference free
// of forms and limits edit mode to the explicitly selected catalog section.
func TestPricesSeparatesCatalogFromEditors(t *testing.T) {
	t.Parallel()
	data := map[string]any{
		"Base":            models.PriceBase{ID: 2, Year: 2026},
		"PriceSection":    "machines",
		"FuelAdjustments": []models.FuelAdjustment{},
		"Loads": []models.LoadLevel{{
			ID: 3, Name: "mittel", CostPerPS: decimal.RequireFromString("0.3"),
		}},
		"TractorViews": []map[string]any{{
			"Tractor": models.Tractor{ID: 4, Ident: "4095", PS: decimal.NewFromInt(100), Active: true},
			"Rates": []map[string]any{{
				"Load": models.LoadLevel{Name: "mittel"}, "Rate": decimal.NewFromInt(30),
			}},
		}},
		"MachineViews": []map[string]any{{
			"Machine": models.Machine{ID: 5, Name: "Schwader", WorkingWidth: decimal.NewFromInt(4), Active: true},
			"Rate":    decimal.NewFromInt(20),
		}},
		"ActiveTractors": 1,
		"ActiveMachines": 1,
	}

	overview := mainContent(t, execPage(t, "prices", data))
	for _, want := range []string{"Aktive Sätze", "4095", "Schwader", "Grundlage bearbeiten"} {
		if !strings.Contains(overview, want) {
			t.Errorf("catalog overview missing %q", want)
		}
	}
	if strings.Contains(overview, `<form`) {
		t.Error("catalog overview exposes edit forms")
	}
	if !strings.Contains(overview, `class="work-surface pricing-workspace"`) {
		t.Error("catalog overview has no opaque work surface")
	}

	// Only inactive entries: the read-only catalog says so instead of drawing
	// empty tables, and its badges count what it lists.
	inactiveTractor := map[string]any{
		"Tractor": models.Tractor{ID: 6, Ident: "Altgerät-T", PS: decimal.NewFromInt(80)},
		"Rates":   []map[string]any{{"Load": models.LoadLevel{Name: "mittel"}, "Rate": decimal.NewFromInt(24)}},
	}
	inactiveMachine := map[string]any{
		"Machine": models.Machine{ID: 7, Name: "Altgerät-M", WorkingWidth: decimal.NewFromInt(3)},
		"Rate":    decimal.NewFromInt(15),
	}
	inactive := map[string]any{}
	for k, v := range data {
		inactive[k] = v
	}
	inactive["TractorViews"] = []map[string]any{inactiveTractor}
	inactive["MachineViews"] = []map[string]any{inactiveMachine}
	inactive["ActiveTractors"], inactive["ActiveMachines"] = 0, 0
	empty := mainContent(t, execPage(t, "prices", inactive))
	for _, want := range []string{"Keine Traktoren hinterlegt.", "Keine Maschinen hinterlegt.", `<span class="badge">0</span>`} {
		if !strings.Contains(empty, want) {
			t.Errorf("catalog with only inactive entries missing %q", want)
		}
	}
	if strings.Contains(empty, `class="dtable catalog-table"`) {
		t.Error("catalog with only inactive entries still draws empty rate tables")
	}

	// Mixed: active rows are listed, inactive ones are not, and the badges
	// count only what is listed.
	mixed := map[string]any{}
	for k, v := range data {
		mixed[k] = v
	}
	mixed["TractorViews"] = append([]map[string]any{inactiveTractor}, data["TractorViews"].([]map[string]any)...)
	mixed["MachineViews"] = append([]map[string]any{inactiveMachine}, data["MachineViews"].([]map[string]any)...)
	both := mainContent(t, execPage(t, "prices", mixed))
	for _, want := range []string{"4095", "Schwader"} {
		if !strings.Contains(both, want) {
			t.Errorf("mixed catalog lost active entry %q", want)
		}
	}
	for _, unwanted := range []string{"Altgerät-T", "Altgerät-M", `<span class="badge">2</span>`} {
		if strings.Contains(both, unwanted) {
			t.Errorf("mixed catalog shows %q", unwanted)
		}
	}

	data["EditMode"] = true
	editor := mainContent(t, execPage(t, "prices", data))
	if !strings.Contains(editor, `action="/prices/machines"`) {
		t.Error("machine editor is missing")
	}
	if !strings.Contains(editor, `class="work-surface pricing-workspace"`) {
		t.Error("catalog editor has no opaque work surface")
	}
	for _, unwanted := range []string{`action="/prices/tractors"`, `action="/prices/loadlevels"`, `id="fuel-adjustments"`} {
		if strings.Contains(editor, unwanted) {
			t.Errorf("machine editor also renders unrelated section %s", unwanted)
		}
	}
	if strings.Contains(editor, `<details class="disclosure form-details" open>`) {
		t.Error("machine cost calculation opens automatically")
	}
}

// mainContent isolates page-specific markup from the shared application shell.
func mainContent(t *testing.T, page string) string {
	t.Helper()
	_, main, ok := strings.Cut(page, `<main class="main"`)
	if !ok {
		t.Fatal("rendered page has no main landmark")
	}
	main, _, _ = strings.Cut(main, "</main>")
	return main
}

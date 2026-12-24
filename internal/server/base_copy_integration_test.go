//go:build integration

package server

import (
	"html"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/d0linger/treckrr/internal/models"
)

// baseContent lists what a price basis holds, per table: every column except
// identities, positions and time stamps. Tables and columns come from the
// schema, so a new one takes part without a change here.
func (e *itEnv) baseContent(baseID int64) map[string][]string {
	e.t.Helper()
	list := func(query string, args ...any) []string {
		rows, err := e.pool.QueryContext(e.ctx, query, args...)
		if err != nil {
			e.t.Fatalf("%s: %v", query, err)
		}
		defer rows.Close()
		var out []string
		for rows.Next() {
			var text string
			if err := rows.Scan(&text); err != nil {
				e.t.Fatal(err)
			}
			out = append(out, text)
		}
		if err := rows.Err(); err != nil {
			e.t.Fatal(err)
		}
		return out
	}
	// The items of a basis go with it; a billing year only refers to it.
	tables := list(`SELECT conrelid::regclass::text FROM pg_constraint
		WHERE contype='f' AND confrelid='price_bases'::regclass AND confdeltype='c' ORDER BY 1`)
	if len(tables) < 5 {
		e.t.Fatalf("item tables of a basis = %v", tables)
	}
	content := map[string][]string{
		"price_bases": list(`SELECT (to_jsonb(b) - ARRAY['id','name','created_at','items_updated_at'])::text
			FROM price_bases b WHERE id=$1`, baseID),
		"parts of a rig": list(`SELECT concat_ws('|', g.name, t.ident, l.name, m.name)
			FROM gespanne g LEFT JOIN tractors t ON t.id=g.tractor_id LEFT JOIN load_levels l ON l.id=g.load_level_id
			LEFT JOIN gespann_machines gm ON gm.gespann_id=g.id LEFT JOIN machines m ON m.id=gm.machine_id
			WHERE g.base_id=$1 ORDER BY 1`, baseID),
	}
	for _, table := range tables {
		content[table] = list(`SELECT (to_jsonb(i) - ARRAY['id','base_id','sort_order','created_at','updated_at',
			'tractor_id','load_level_id'])::text FROM `+table+` i WHERE base_id=$1 ORDER BY 1`, baseID)
	}
	return content
}

// baseNamed returns the id of the basis with this name.
func (e *itEnv) baseNamed(name string) int64 {
	e.t.Helper()
	var id int64
	if err := e.pool.QueryRowContext(e.ctx, `SELECT id FROM price_bases WHERE name=$1`, name).Scan(&id); err != nil {
		e.t.Fatalf("basis %q: %v", name, err)
	}
	return id
}

// TestUpliftOfZeroEqualsACopyIntegration holds the two ways to copy a price
// basis to one result. An uplift once lost the diesel surcharge and the cost
// model of the machines without a word.
func TestUpliftOfZeroEqualsACopyIntegration(t *testing.T) {
	e := newItEnv(t)
	const year = 2998
	names := []string{"IT-Kopie " + e.uname, "IT-Anpassung " + e.uname}
	t.Cleanup(func() {
		if _, err := e.pool.ExecContext(e.ctx, `DELETE FROM price_bases WHERE name = ANY($1)`, names); err != nil {
			t.Errorf("cleanup copied bases: %v", err)
		}
	})
	for _, a := range []struct {
		from   time.Time
		label  string
		amount string
	}{
		{time.Date(year-1, 5, 1, 0, 0, 0, 0, time.UTC), "Diesel Frühjahr", "3"},
		{time.Date(year-1, 10, 1, 0, 0, 0, 0, time.UTC), "Dieselzuschlag", "4.2"},
		{time.Date(year, 4, 1, 0, 0, 0, 0, time.UTC), "Dieselzuschlag ab April", "6"},
	} {
		if err := e.st.SaveFuelAdjustment(e.ctx, &models.FuelAdjustment{BaseID: e.baseID64, EffectiveFrom: a.from,
			Label: a.label, AmountPerH: decimal.RequireFromString(a.amount)}); err != nil {
			t.Fatal(err)
		}
	}
	if err := e.st.UpdateMachineCostModel(e.ctx, e.baseID64, models.Machine{
		ID: e.machineID, AcquisitionCost: decimal.NewFromInt(20000), ResidualValue: decimal.NewFromInt(2000),
		UsefulYears: 12, AnnualHours: decimal.NewFromInt(150), FuelCostPerH: decimal.NewFromInt(3),
		AnnualMaintenance: decimal.NewFromInt(400), AnnualInsurance: decimal.NewFromInt(120),
		AnnualOtherCost: decimal.NewFromInt(60),
	}, true); err != nil {
		t.Fatal(err)
	}
	if err := e.st.UpdateBaseBillingRule(e.ctx, e.baseID64, decimal.RequireFromString("0.25"), decimal.NewFromInt(1)); err != nil {
		t.Fatal(err)
	}

	source := itoa64(e.baseID64)
	e.post("/bases", url.Values{"year": {itoa(year)}, "name": {names[0]}, "source_base_id": {source}})
	preview := html.UnescapeString(e.post("/bases/uplift/preview", url.Values{
		"year": {itoa(year)}, "name": {names[1]}, "source_base_id": {source}, "round": {"0.01"},
	}))
	for _, want := range []string{"Dieselzuschlag", "4,20 €", "01.01.2998", "Dieselzuschlag ab April", "6,00 €", "01.04.2998"} {
		if !strings.Contains(preview, want) {
			t.Errorf("the preview does not name the surcharge it carries: lacks %q", want)
		}
	}
	if strings.Contains(preview, "Diesel Frühjahr") {
		t.Error("the preview names a surcharge that was replaced before the new basis starts")
	}
	result := html.UnescapeString(e.post("/bases/import", url.Values{
		"year": {itoa(year)}, "name": {names[1]}, "source_base_id": {source}, "csv": {extractValue(t, preview, "csv")},
	}))
	if !strings.Contains(result, "Dieselzuschlag") {
		t.Error("the success message does not name the surcharge")
	}

	copied, adjusted := e.baseContent(e.baseNamed(names[0])), e.baseContent(e.baseNamed(names[1]))
	for table, want := range copied {
		if len(want) == 0 {
			t.Errorf("%s: the fixture has no row, so nothing is compared", table)
		}
		if got := adjusted[table]; !slices.Equal(got, want) {
			t.Errorf("%s differs after an uplift of 0 %%\ncopy:   %v\nuplift: %v", table, want, got)
		}
	}
	if got := adjusted["fuel_adjustments"]; len(got) != 2 {
		t.Errorf("surcharges of the new basis = %v, want the one in force on 1 January and the later one", got)
	}
}

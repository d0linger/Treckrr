//go:build integration

package server

import (
	"fmt"
	"net/url"
	"strings"
	"testing"

	"github.com/d0linger/treckrr/internal/models"
)

// TestSettingsAuditNamesEveryChangeIntegration: every stored setting that
// changes appears in the trail with its old and new value.
func TestSettingsAuditNamesEveryChangeIntegration(t *testing.T) {
	e := newItEnv(t)
	last := func(action, entity string, id int64) string {
		details := e.auditDetails(action, entity, id)
		if len(details) == 0 {
			t.Fatalf("no audit entry for %s %s", action, entity)
		}
		return details[len(details)-1]
	}
	company := url.Values{"name": {"Hof"}, "tax_mode": {"regel"}, "vat_rate": {"13"}, "invoice_start": {"1"}, "payment_term_days": {"14"}, "dunning_grace_days": {"14"}}
	e.post("/admin/company", company)
	for name, tc := range map[string]struct{ value, want string }{
		"skonto_pct": {"2", "Skonto (%): 0 → 2"}, "skonto_days": {"10", "Skonto-Tage: 0 → 10"},
		"dunning_fee_1": {"5", "Mahnspesen 1. Stufe: 0 → 5"}, "dunning_fee_2": {"8", "Mahnspesen 2. Stufe: 0 → 8"},
		"dunning_grace_days": {"7", "Nachfrist auf Mahnungen (Tage): 14 → 7"},
		"invoice_prefix":     {"HOF", "Rechnungs-Präfix: — → HOF"}, "invoice_start": {"40", "Erste Rechnungsnummer: 1 → 40"},
		"small_business_limit": {"55000", "Kleinunternehmergrenze: 0 → 55000"},
		"travel_flat":          {"20", "Anfahrt pauschal: 0 → 20"}, "travel_per_km": {"1,5", "Anfahrt je km: 0 → 1.5"},
		"mail_signature": {"Gruß", "E-Mail-Signatur: — → Gruß"}, "mail_cc": {"cc@example.invalid", "E-Mail-Kopie an: — → cc@example.invalid"},
		"einvoice_street": {"Weg 1", "E-Rechnungs-Straße: — → Weg 1"}, "einvoice_zip": {"4710", "E-Rechnungs-PLZ: — → 4710"},
		"einvoice_town": {"Ort", "E-Rechnungs-Ort: — → Ort"}, "einvoice_country_code": {"DE", "E-Rechnungs-Land: AT → DE"},
	} {
		changed := url.Values{}
		for key, value := range company {
			changed[key] = value
		}
		changed.Set(name, tc.value)
		e.post("/admin/company", changed)
		if got := last("update", "company", 1); got != tc.want {
			t.Errorf("company %s: detail = %q, want %q", name, got, tc.want)
		}
		e.post("/admin/company", company)
	}

	company.Set("skonto_pct", "2,5")
	e.post("/admin/company", company)
	company.Set("skonto_pct", "2,54") // stored with one decimal, so nothing changes
	company.Set("vat_rate", "13,004") // and this one with two
	e.post("/admin/company", company)
	if got := last("update", "company", 1); got != "Betriebsdaten aktualisiert" {
		t.Errorf("unchanged after rounding: detail = %q", got)
	}

	neighbor := url.Values{"name": {"Nachbar " + e.uname}}
	path := fmt.Sprintf("/neighbors/%d/update", e.neighborID)
	e.post(path, neighbor)
	for name, tc := range map[string]struct{ value, want string }{
		"email": {"n@example.invalid", "E-Mail: — → hinterlegt"}, "payment_term_days": {"0", "Zahlungsziel: Betriebsstandard → 0"},
		"einvoice_street": {"Weg 2", "E-Rechnungs-Straße: — → hinterlegt"}, "einvoice_order_id": {"A-1", "Auftragsreferenz: — → A-1"},
	} {
		changed := url.Values{"name": neighbor["name"], name: {tc.value}}
		e.post(path, changed)
		if got := last("update", "neighbor", e.neighborID); got != tc.want {
			t.Errorf("neighbor %s: detail = %q, want %q", name, got, tc.want)
		}
		e.post(path, neighbor)
	}
}

// TestHiddenChange: the log says what happened to a contact detail, not its value.
func TestHiddenChange(t *testing.T) {
	for _, tc := range []struct{ before, after, want string }{
		{"a@example.invalid", "a@example.invalid", ""},
		{"", "a@example.invalid", "E-Mail: — → hinterlegt"},
		{"a@example.invalid", "", "E-Mail: hinterlegt → —"},
		{"a@example.invalid", "b@example.invalid", "E-Mail: hinterlegt → geändert"},
	} {
		if got := diffFields(hiddenChange("E-Mail", tc.before, tc.after)); got != tc.want {
			t.Errorf("%q to %q = %q, want %q", tc.before, tc.after, got, tc.want)
		}
	}
}

// TestCompanyWholeNumbersIntegration: a mistyped number is refused instead of
// silently becoming the default.
func TestCompanyWholeNumbersIntegration(t *testing.T) {
	e := newItEnv(t)
	company := url.Values{"name": {"Hof"}, "tax_mode": {"pauschal"}, "invoice_start": {"40"}, "payment_term_days": {"30"}}
	e.post("/admin/company", company)
	for field, value := range map[string]string{"invoice_start": "4O", "payment_term_days": "400", "dunning_grace_days": "x", "skonto_days": "-1"} {
		changed := url.Values{"name": {"Hof"}, "tax_mode": {"pauschal"}, field: {value}}
		if page := e.post("/admin/company", changed); !strings.Contains(page, "muss eine ganze Zahl zwischen") {
			t.Errorf("%s=%q was not refused", field, value)
		}
	}
	got, err := e.st.GetCompany(e.ctx)
	if err != nil || got.InvoiceStart != 40 || got.PaymentTermDays != 30 {
		t.Errorf("stored start %d, term %d, %v", got.InvoiceStart, got.PaymentTermDays, err)
	}
}

// TestUserCreateRefusalsIntegration: an unknown role is refused, not replaced.
func TestUserCreateRefusalsIntegration(t *testing.T) {
	e := newItEnv(t)
	name := "role-" + e.uname
	t.Cleanup(func() { _, _ = e.pool.Exec(`DELETE FROM users WHERE username=$1`, name) })
	form := url.Values{"username": {name}, "password": {"Created-password-123"}, "role": {"owner"}}
	if page := e.post("/admin/users", form); !strings.Contains(page, "Unbekannte Rolle.") {
		t.Error("unknown role was not refused")
	}
	var users int
	if err := e.pool.QueryRowContext(e.ctx, `SELECT count(*) FROM users WHERE username=$1`, name).Scan(&users); err != nil || users != 0 {
		t.Fatalf("accounts = %d, %v", users, err)
	}
	form.Set("role", models.RoleViewer)
	for _, want := range []string{"Benutzer angelegt.", "bereits vergeben"} {
		if page := e.post("/admin/users", form); !strings.Contains(page, want) {
			t.Errorf("the page does not say %q", want)
		}
	}
}

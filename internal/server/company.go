package server

import (
	"fmt"
	"log/slog"
	"net/http"
	netmail "net/mail"
	"regexp"
	"strconv"
	"strings"

	"github.com/d0linger/treckrr/internal/models"

	"github.com/shopspring/decimal"
)

// handleCompany renders the Betriebsdaten (sender/invoice settings) form.
func (s *Server) handleCompany(w http.ResponseWriter, r *http.Request) {
	c, err := s.store.GetCompany(r.Context())
	if err != nil {
		s.serverError(w, r.URL.Path, err)
		return
	}
	structured, err := s.store.GetCompanyEInvoiceParty(r.Context())
	if err != nil {
		s.serverError(w, r.URL.Path, err)
		return
	}
	c.EInvoiceStreet, c.EInvoiceZIP = structured.Street, structured.ZIP
	c.EInvoiceTown, c.EInvoiceCountryCode = structured.Town, structured.CountryCode
	data := s.newPage(w, r, "Betriebsdaten", "company")
	data["Company"] = c
	s.render(w, r, "company", data)
}

// prefixShape guards the Nummernkreis prefix (see 0046's CHECK constraint).
var prefixShape = regexp.MustCompile(`^[A-Za-z0-9]{0,10}$`)

var countryCodeShape = regexp.MustCompile(`^[A-Z]{2}$`)

// handleCompanySave persists the Betriebsdaten.
func (s *Server) handleCompanySave(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		s.badRequest(w, "Die Anfrage konnte nicht verarbeitet werden — bitte die Seite neu laden und erneut versuchen.")
		return
	}
	// The decimal parser is already bounded; reject oversized values explicitly
	// rather than silently replacing saved settings with its invalid-input zero.
	for _, field := range []struct{ name, label string }{
		{name: "dunning_fee_1", label: "Mahnspesen 1. Stufe"},
		{name: "dunning_fee_2", label: "Mahnspesen 2. Stufe"},
		{name: "vat_rate", label: "USt-Satz"},
		{name: "travel_flat", label: "Anfahrt pauschal"},
		{name: "travel_per_km", label: "Anfahrt je km"},
		{name: "small_business_limit", label: "Kleinunternehmergrenze"},
	} {
		if s.tooLong(
			w,
			r,
			field.label,
			r.FormValue(field.name),
			maxDecimalLen,
		) {
			redirect(w, r, "/admin/company")
			return
		}
	}
	c := models.Company{
		Name:           trimmed(r, "name"),
		Address:        trimmed(r, "address"),
		TaxID:          trimmed(r, "tax_id"),
		TaxNote:        trimmed(r, "tax_note"),
		TaxMode:        r.FormValue("tax_mode"),
		IBAN:           strings.ToUpper(strings.Join(strings.Fields(r.FormValue("iban")), " ")),
		EInvoiceStreet: trimmed(r, "einvoice_street"), EInvoiceZIP: trimmed(r, "einvoice_zip"),
		EInvoiceTown:        trimmed(r, "einvoice_town"),
		EInvoiceCountryCode: strings.ToUpper(trimmed(r, "einvoice_country_code")),
	}
	if c.EInvoiceCountryCode == "" {
		c.EInvoiceCountryCode = "AT"
	}
	if !countryCodeShape.MatchString(c.EInvoiceCountryCode) {
		s.setFlash(w, r, "error", "E-Rechnungs-Ländercode muss aus zwei Buchstaben bestehen (z. B. AT).")
		redirect(w, r, "/admin/company")
		return
	}
	// The grouping in fours stays as typed: it is printed that way.
	if c.IBAN != "" && !ibanShape.MatchString(strings.ReplaceAll(c.IBAN, " ", "")) {
		s.setFlash(w, r, "error", "Ungültige IBAN.")
		redirect(w, r, "/admin/company")
		return
	}
	switch c.TaxMode {
	case "kleinunternehmer", "pauschal", "regel":
	default:
		c.TaxMode = "pauschal"
	}
	// Empty switches a surcharge or the turnover watch off. A typing mistake must
	// not do that, so it is refused.
	for _, field := range []struct {
		target      *decimal.Decimal
		name, label string
	}{
		{&c.VATRate, "vat_rate", "USt-Satz"},
		{&c.DunningFee1, "dunning_fee_1", "Mahnspesen 1. Stufe"},
		{&c.DunningFee2, "dunning_fee_2", "Mahnspesen 2. Stufe"},
		{&c.TravelFlat, "travel_flat", "Anfahrt pauschal"},
		{&c.TravelPerKm, "travel_per_km", "Anfahrt je km"},
		{&c.SmallBusinessLimit, "small_business_limit", "Kleinunternehmergrenze"},
	} {
		value, ok := s.catalogDecimal(w, r, field.name, field.label, false)
		if !ok {
			redirect(w, r, "/admin/company")
			return
		}
		*field.target = value
	}
	if c.VATRate.GreaterThan(decimal.NewFromInt(100)) {
		s.setFlash(w, r, "error", "Der USt-Satz darf höchstens 100 % betragen.")
		redirect(w, r, "/admin/company")
		return
	}
	// Nummernkreis (Nr. 49): Präfix strikt alphanumerisch — ein Trennzeichen im
	// Präfix würde die Sequenz-Erkennung (split_part) brechen, deshalb harte
	// Ablehnung statt stillem Verwerfen.
	prefix := trimmed(r, "invoice_prefix")
	if !prefixShape.MatchString(prefix) {
		s.setFlash(w, r, "error", "Rechnungs-Präfix: nur Buchstaben/Ziffern, max. 10 Zeichen.")
		redirect(w, r, "/admin/company")
		return
	}
	c.InvoicePrefix = prefix
	for _, field := range []struct {
		target          *int
		name, label     string
		empty, min, max int
	}{
		{&c.InvoiceStart, "invoice_start", "Start-Rechnungsnummer", 1, 1, 999999},
		{&c.PaymentTermDays, "payment_term_days", "Zahlungsziel", 14, 0, 365},
		{&c.DunningGraceDays, "dunning_grace_days", "Nachfrist auf Mahnungen", 14, 0, 365},
		{&c.SkontoDays, "skonto_days", "Skonto-Frist", 0, 0, 90},
	} {
		*field.target = field.empty
		value := trimmed(r, field.name)
		if value == "" {
			continue
		}
		n, err := strconv.Atoi(value)
		if err != nil || n < field.min || n > field.max {
			s.setFlash(w, r, "error", fmt.Sprintf("%s muss eine ganze Zahl zwischen %d und %d sein.", field.label, field.min, field.max))
			redirect(w, r, "/admin/company")
			return
		}
		*field.target = n
	}
	// E-Mail-Vorlage und Kopie-Empfänger (Nr. 99). Eine ungültige CC-Adresse
	// wird abgewiesen statt still verworfen — sonst glaubt der Betrieb, der
	// Steuerberater bekomme Kopien, und niemand merkt das Gegenteil.
	c.MailSignature = trimmed(r, "mail_signature")
	c.MailCC = trimmed(r, "mail_cc")
	if c.MailCC != "" {
		if _, err := netmail.ParseAddress(c.MailCC); err != nil {
			s.setFlash(w, r, "error", "Ungültige CC-Adresse für den Mail-Versand.")
			redirect(w, r, "/admin/company")
			return
		}
	}
	if s.tooLong(w, r, "Signatur", c.MailSignature, maxNoteLen) ||
		s.tooLong(w, r, "CC-Adresse", c.MailCC, maxNameLen) {
		redirect(w, r, "/admin/company")
		return
	}
	// Skonto-Angebot: 0-10 %% / 0-90 Tage; beides 0 = keine Klausel.
	if value := trimmed(r, "skonto_pct"); value != "" {
		pct, ok := parseGermanDecimalOK(value)
		if !ok || pct.IsNegative() || pct.GreaterThan(decimal.NewFromInt(10)) {
			s.setFlash(w, r, "error", "Skonto muss zwischen 0 und 10 % liegen.")
			redirect(w, r, "/admin/company")
			return
		}
		c.SkontoPct = pct
	}
	if s.tooLong(w, r, "Name", c.Name, maxNameLen) ||
		s.tooLong(w, r, "Adresse", c.Address, maxNoteLen) ||
		s.tooLong(w, r, "UID/Steuernummer", c.TaxID, maxNameLen) ||
		s.tooLong(w, r, "IBAN", c.IBAN, maxNameLen) ||
		s.tooLong(w, r, "Steuerhinweis", c.TaxNote, maxNoteLen) ||
		s.tooLong(w, r, "E-Rechnungs-Straße", c.EInvoiceStreet, maxNameLen) ||
		s.tooLong(w, r, "E-Rechnungs-PLZ", c.EInvoiceZIP, maxNameLen) ||
		s.tooLong(w, r, "E-Rechnungs-Ort", c.EInvoiceTown, maxNameLen) {
		redirect(w, r, "/admin/company")
		return
	}
	// Snapshot the current values before overwriting, so the audit trail can show
	// what actually changed (old → new) like the other update handlers do. If the
	// read fails, we have no trustworthy "before" — skip the diff rather than emit a
	// bogus one built from a zero-value company (which would show every field as
	// newly set).
	before, beforeErr := s.store.GetCompany(r.Context())
	if err := s.store.UpdateCompany(r.Context(), c); err != nil {
		slog.Error("company update failed", "err", sanitizeLog(err.Error()))
		s.setFlash(w, r, "error", "Speichern fehlgeschlagen.")
	} else {
		detail := "Betriebsdaten aktualisiert"
		// The database rounds to the decimals of its columns, so the trail compares
		// what is stored, not what was typed.
		stored, storedErr := s.store.GetCompany(r.Context())
		if beforeErr == nil && storedErr == nil {
			c = stored
			// Business fields are logged in clear (as neighbor UID already is). The
			// IBAN is handled separately (masked, and robust to same-tail swaps) by
			// ibanChangeMarker, so it is not passed to diffFields.
			d := diffFields(
				fieldChange{"Name", before.Name, c.Name},
				fieldChange{"Adresse", before.Address, c.Address},
				fieldChange{"UID/Steuernr.", before.TaxID, c.TaxID},
				fieldChange{"Steuerhinweis", before.TaxNote, c.TaxNote},
				fieldChange{"Steuermodus", before.TaxMode, c.TaxMode},
				decimalChange("USt-Satz", before.VATRate, c.VATRate),
				decimalChange("Kleinunternehmergrenze", before.SmallBusinessLimit, c.SmallBusinessLimit),
				intChange("Zahlungsziel", before.PaymentTermDays, c.PaymentTermDays),
				decimalChange("Skonto (%)", before.SkontoPct, c.SkontoPct),
				intChange("Skonto-Tage", before.SkontoDays, c.SkontoDays),
				decimalChange("Mahnspesen 1. Stufe", before.DunningFee1, c.DunningFee1),
				decimalChange("Mahnspesen 2. Stufe", before.DunningFee2, c.DunningFee2),
				intChange("Nachfrist auf Mahnungen (Tage)", before.DunningGraceDays, c.DunningGraceDays),
				fieldChange{"Rechnungs-Präfix", before.InvoicePrefix, c.InvoicePrefix},
				intChange("Erste Rechnungsnummer", before.InvoiceStart, c.InvoiceStart),
				decimalChange("Anfahrt pauschal", before.TravelFlat, c.TravelFlat),
				decimalChange("Anfahrt je km", before.TravelPerKm, c.TravelPerKm),
				fieldChange{"E-Mail-Signatur", before.MailSignature, c.MailSignature},
				fieldChange{"E-Mail-Kopie an", before.MailCC, c.MailCC},
				fieldChange{"E-Rechnungs-Straße", before.EInvoiceStreet, c.EInvoiceStreet},
				fieldChange{"E-Rechnungs-PLZ", before.EInvoiceZIP, c.EInvoiceZIP},
				fieldChange{"E-Rechnungs-Ort", before.EInvoiceTown, c.EInvoiceTown},
				fieldChange{"E-Rechnungs-Land", before.EInvoiceCountryCode, c.EInvoiceCountryCode},
			)
			if iban := ibanChangeMarker(before.IBAN, c.IBAN); iban != "" {
				if d == "" {
					d = iban
				} else {
					d += " · " + iban
				}
			}
			if d != "" {
				detail = d
			}
		}
		s.audit(r, "update", "company", 1, detail)
		s.setFlash(w, r, "success", "Betriebsdaten gespeichert.")
	}
	redirect(w, r, "/admin/company")
}

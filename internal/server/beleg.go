package server

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/shopspring/decimal"

	"github.com/d0linger/treckrr/internal/auth"
	"github.com/d0linger/treckrr/internal/calc"
	"github.com/d0linger/treckrr/internal/einvoice"
	"github.com/d0linger/treckrr/internal/mail"
	"github.com/d0linger/treckrr/internal/metrics"
	"github.com/d0linger/treckrr/internal/models"
	"github.com/d0linger/treckrr/internal/store"
)

// BelegTractorLoad is one Belastungsstufe a tractor was used at this year: its
// €/PS·h, the resulting tractor €/h, and the machines run with that combination.
type BelegTractorLoad struct {
	Load     string
	CostPS   string
	Rate     decimal.Decimal
	Machines []string
}

// BelegTractor groups the load levels a tractor was used at this year. Ident and
// PS fill the left "rail" column of the Traktoren table.
type BelegTractor struct {
	Ident string
	PS    string
	Loads []BelegTractorLoad
}

// BelegMachine is one machine used this year, with its €/AB·h and €/h.
type BelegMachine struct {
	Name   string
	Width  string
	CostAB string
	Rate   decimal.Decimal
}

// BelegCalculation explains a stored line without recomputing it from current
// master data. Difference exposes any historical correction to multiplication.
type BelegCalculation struct {
	Quantity            decimal.Decimal
	Unit                string
	UnitPrice           decimal.Decimal
	Raw                 decimal.Decimal
	Rounded             decimal.Decimal
	Stored              decimal.Decimal
	Difference          decimal.Decimal
	MachineParts        []store.EntryMachineSnapshot
	MachineLabels       string
	LegacyMachines      bool
	FuelAdjustmentLabel string
	FuelAdjustmentPerH  decimal.Decimal
}

// Corrected reports whether the stored amount differs from the rounded formula.
func (c BelegCalculation) Corrected() bool { return !c.Difference.IsZero() }

// BelegEntry pairs a booking with its cent-exact stored calculation path.
type BelegEntry struct {
	models.Entry
	Calculation BelegCalculation
	// Signed is the on-site signature (metadata only), nil when unsigned.
	Signed *models.EntrySignature
}

// BelegDay groups a neighbor's bookings by calendar day so the date is shown once
// per day (a left rail marks the continuation rows), keeping a long list compact.
type BelegDay struct {
	Date    string
	Entries []BelegEntry
}

// BelegService is one distinct Leistung aggregated across the year — booking
// count, total hours and total cost — for the optional "Bündeln" (grouped) view.
type BelegService struct {
	Label string
	Count int
	Hours decimal.Decimal
	Cost  decimal.Decimal
}

// deu formats a decimal in German notation (comma) without trailing zeros,
// e.g. 1.1500 -> "1,15", 0.4752 -> "0,4752", 100 -> "100".
func deu(d decimal.Decimal) string {
	s := d.String()
	if strings.Contains(s, ".") {
		s = strings.TrimRight(strings.TrimRight(s, "0"), ".")
	}
	return strings.ReplaceAll(s, ".", ",")
}

// deu2 is like deu but keeps at least two decimals, for unit prices (€/PS·h,
// €/AB·h): 0.4 -> "0,40", 12 -> "12,00", 0.4752 -> "0,4752".
func deu2(d decimal.Decimal) string {
	s := deu(d)
	if i := strings.IndexByte(s, ','); i < 0 {
		s += ",00"
	} else if n := len(s) - i - 1; n < 2 {
		s += strings.Repeat("0", 2-n)
	}
	return s
}

// buildBelegView assembles the full Beleg view model for a neighbor+year: the
// bookings table, totals, ledger, payments, invoice/snapshot state, EPC-QR and the
// Kostengrundlage appendix. Shared by the authenticated Beleg page and the public
// share link so both render the identical document.
func (s *Server) buildBelegView(r *http.Request, neighbor *models.Neighbor, year *models.BillingYear) (belegView, error) {
	account, err := s.settlements().Load(r.Context(), year.ID, neighbor.ID)
	if err != nil {
		return belegView{}, err
	}
	entries := account.Entries
	cost, hours := account.Cost, account.Hours
	ledger, ledgerSum := account.Ledger, account.LedgerSum

	// Basis items (ordered lists + id lookups) for the Kostengrundlage.
	catalog, err := s.loadPriceCatalog(r.Context(), year.BaseID, false)
	if err != nil {
		return belegView{}, err
	}
	tractorList, loadList, machineList := catalog.Tractors, catalog.Loads, catalog.Machines
	tractorByID := map[int64]models.Tractor{}
	for _, t := range tractorList {
		tractorByID[t.ID] = t
	}
	loadByID := map[int64]models.LoadLevel{}
	for _, l := range loadList {
		loadByID[l.ID] = l
	}
	machineByID := map[int64]models.Machine{}
	for _, m := range machineList {
		machineByID[m.ID] = m
	}

	// Collect which catalog rates were used with THIS neighbor this year: which
	// tractors, at which load levels, and which machines with each — plus the set
	// of machines used overall. This includes both outgoing entries and incoming
	// structured ledger bookings; the direction changes the balance, not the rate
	// explanation the Beleg owes its reader. Voided positions don't count.
	usedTractor := map[int64]map[int64]map[int64]bool{} // tractor -> load -> set(machine)
	usedMachine := map[int64]bool{}
	collectCatalogUsage := func(tractorID, loadLevelID *int64, machineIDs []int64) bool {
		collected := false
		used := make([]int64, 0, len(machineIDs))
		for _, mid := range machineIDs {
			if _, ok := machineByID[mid]; ok {
				used = append(used, mid)
				usedMachine[mid] = true
				collected = true
			}
		}
		if tractorID == nil || loadLevelID == nil {
			return collected
		}
		if _, ok := tractorByID[*tractorID]; !ok {
			return collected
		}
		if _, ok := loadByID[*loadLevelID]; !ok {
			return collected
		}
		collected = true
		loads := usedTractor[*tractorID]
		if loads == nil {
			loads = map[int64]map[int64]bool{}
			usedTractor[*tractorID] = loads
		}
		set := loads[*loadLevelID]
		if set == nil {
			set = map[int64]bool{}
			loads[*loadLevelID] = set
		}
		for _, mid := range used {
			set[mid] = true
		}
		return collected
	}
	// One batched lookup of every booking's machines (avoids a per-entry query).
	machineIDsByEntry, err := s.store.EntryMachineIDsByNeighborYear(r.Context(), neighbor.ID, year.ID)
	if err != nil {
		return belegView{}, err
	}
	bookings := 0
	for _, e := range entries {
		if e.Voided {
			continue
		}
		bookings++
		// Machines-only bookings still need their machine rate explained in the
		// appendix even though no tractor rate appears on the document.
		collectCatalogUsage(e.TractorID, e.LoadLevelID, machineIDsByEntry[e.ID])
	}
	grundCatalogReference := false
	for _, posting := range ledger {
		if posting.Voided || posting.Booking == nil || posting.Booking.Kind != "equipment" {
			continue
		}
		if collectCatalogUsage(posting.Booking.TractorID, posting.Booking.LoadLevelID, posting.Booking.MachineIDs) {
			grundCatalogReference = true
		}
	}

	// Build the two tables in the basis' own order (tractors, load levels,
	// machines), keeping only what was used.
	var gTractors []BelegTractor
	for _, t := range tractorList {
		loads := usedTractor[t.ID]
		if loads == nil {
			continue
		}
		ident := t.Ident
		if ident == "" {
			ident = t.Name
		}
		bt := BelegTractor{Ident: ident, PS: deu(t.PS)}
		for _, l := range loadList {
			set := loads[l.ID]
			if set == nil {
				continue
			}
			btl := BelegTractorLoad{Load: l.Name, CostPS: deu2(l.CostPerPS), Rate: calc.TractorRate(t, l)}
			for _, m := range machineList {
				if set[m.ID] {
					btl.Machines = append(btl.Machines, m.Name)
				}
			}
			bt.Loads = append(bt.Loads, btl)
		}
		if len(bt.Loads) > 0 {
			gTractors = append(gTractors, bt)
		}
	}
	var gMachines []BelegMachine
	for _, m := range machineList {
		if usedMachine[m.ID] {
			gMachines = append(gMachines, BelegMachine{Name: m.Name, Width: deu(m.WorkingWidth), CostAB: deu2(m.CostPerAB), Rate: calc.MachineRate(m)})
		}
	}

	snapshots, err := s.store.EntryMachineSnapshotsByNeighborYear(r.Context(), neighbor.ID, year.ID)
	if err != nil {
		return belegView{}, err
	}
	signatures, err := s.store.SignaturesByNeighborYear(r.Context(), neighbor.ID, year.ID)
	if err != nil {
		return belegView{}, err
	}
	// Group bookings by day (date shown once per day) and aggregate identical
	// Leistungen for the optional "Bündeln" view. Both render the same bookings as
	// the flat list; totals are unchanged (voided bookings are excluded from the
	// aggregate, exactly as they are from the totals). Entries arrive date-ordered.
	var days []BelegDay
	for _, e := range entries {
		qty, unit, unitPrice := e.Hours, "h", e.HourlyRate
		if e.Unit != "" && e.Unit != "h" {
			qty, unit, unitPrice = e.Quantity, e.Unit, e.UnitPrice
		}
		raw := qty.Mul(unitPrice)
		parts := snapshots[e.ID]
		calculation := BelegCalculation{
			Quantity: qty, Unit: unit, UnitPrice: unitPrice, Raw: raw,
			Rounded: raw.Round(2), Stored: e.Cost, Difference: e.Cost.Sub(raw.Round(2)),
			MachineParts: parts, MachineLabels: e.MachineLabels,
			LegacyMachines:      len(parts) == 0 && strings.TrimSpace(e.MachineLabels) != "",
			FuelAdjustmentLabel: e.FuelAdjustmentLabel,
			FuelAdjustmentPerH:  e.FuelAdjustmentPerH,
		}
		view := BelegEntry{Entry: e, Calculation: calculation}
		if sig, ok := signatures[e.ID]; ok {
			view.Signed = &sig
		}
		d := e.Date.Format("02.01.")
		if n := len(days); n > 0 && days[n-1].Date == d {
			days[n-1].Entries = append(days[n-1].Entries, view)
		} else {
			days = append(days, BelegDay{Date: d, Entries: []BelegEntry{view}})
		}
	}
	svcByLabel := map[string]*BelegService{}
	var svcOrder []string
	for _, e := range entries {
		if e.Voided {
			continue
		}
		// Same precedence as the flat view: task label, else the booking note,
		// else "Sonstige" — so the grouped view labels match.
		label := e.TaskLabel
		if label == "" {
			label = e.Note
		}
		if label == "" {
			label = "Sonstige"
		}
		g := svcByLabel[label]
		if g == nil {
			g = &BelegService{Label: label}
			svcByLabel[label] = g
			svcOrder = append(svcOrder, label)
		}
		g.Count++
		g.Hours = g.Hours.Add(e.Hours)
		g.Cost = g.Cost.Add(e.Cost)
	}
	groups := make([]BelegService, 0, len(svcOrder))
	for _, l := range svcOrder {
		groups = append(groups, *svcByLabel[l])
	}
	sort.SliceStable(groups, func(i, j int) bool { return groups[i].Cost.GreaterThan(groups[j].Cost) })

	// Payments toward this year and the resulting live open balance. Formal
	// invoice settlement is reconciled separately below from the frozen gross.
	payments, paidSum := account.Payments, account.PaidSum
	remaining, err := s.settlements().PayableRemaining(r.Context(), year.ID, neighbor.ID)
	if err != nil {
		return belegView{}, err
	}
	// Frozen gross for issued work plus pending net, credits and ledger,
	// before cash already received. Live service cost stays separately labeled net.
	saldo := remaining.Add(paidSum)
	paid := remaining.IsZero() // fully settled; a negative rest is a Guthaben I owe

	// Invoice (Rechnung) mode: sender settings + the issued number (if any).
	company, err := s.store.GetCompany(r.Context())
	if err != nil {
		return belegView{}, err
	}
	// Annual account data never masquerades as a frozen invoice.
	var invoice models.Invoice
	hasInvoice := false
	// Document history (invoice, its storno, credit notes) and the total credited by
	// active Gutschriften (their gross is stored negative). Not best-effort: a lookup
	// failure would understate the credited amount and thus overstate what is still
	// to pay, so surface it rather than render a wrong total.
	documents, err := s.store.ListInvoiceDocuments(r.Context(), year.ID, neighbor.ID)
	if err != nil {
		return belegView{}, err
	}
	var invCredits decimal.Decimal // negative: sum of active credit-note gross
	var issuedVAT decimal.Decimal
	for _, d := range documents {
		if d.Kind == "gutschrift" && d.Status == "issued" && d.Content != nil {
			invCredits = invCredits.Add(d.Content.Gross)
		}
		if d.Kind == "invoice" && d.Status == "issued" && d.Content != nil {
			issuedVAT = issuedVAT.Add(d.Content.VATAmount)
		}
	}

	view := belegView{
		Neighbor: neighbor, Days: days, HasCalculationPath: true,
		Groups: groups, CanBundle: len(groups) > 0 && len(groups) < bookings,
		Bundle:    r.URL.Query().Get("bundeln") == "1",
		TotalCost: cost, TotalHours: hours,
		Ledger: ledger, LedgerSum: ledgerSum, Saldo: saldo,
		IssuedVAT: issuedVAT,
		// Reconcile only stored account/document values; never recalculate old
		// invoices using today's tax rate or rewrite their rounding differences.
		InvoiceReconciliation: saldo.Sub(cost).Sub(ledgerSum).Sub(invCredits).Sub(issuedVAT),
		Completed:             year.Completed(), Paid: paid, Credit: remaining.IsNegative(),
		Payments: payments, PaidSum: paidSum, Remaining: remaining,
		HasPayments: len(payments) > 0,
		Company:     company, HasInvoice: hasInvoice, Invoice: invoice,
	}
	if hasInvoice {
		view.EInvoiceMissing = einvoice.MissingFields(invoice)
	}
	view.Rechnung = hasInvoice && r.URL.Query().Get("rechnung") == "1"
	// Invoice reconciliation. USt is computed on the Leistungsentgelt (the
	// services actually supplied) — NOT on the mutual-claim-netted saldo — so
	// the tax base stays correct regardless of any Verrechnung. The Verrechnung
	// and payments already received are then shown as settlement lines that
	// reduce the amount still to pay. USt is shown for §22 (pauschal) and regel,
	// not for Kleinunternehmer.
	invShowVAT := (company.TaxMode == "pauschal" || company.TaxMode == "regel") && company.VATRate.IsPositive()
	invRate := company.VATRate
	invNet := cost
	var invUSt decimal.Decimal
	if invShowVAT {
		rate := invRate.Div(decimal.NewFromInt(100))
		invUSt = invNet.Mul(rate).Round(2)
	}
	invBrutto := invNet.Add(invUSt)
	// Festschreibung: once a Rechnung is issued, its substance is frozen. Render the
	// document (net/USt/brutto/rate) from the immutable snapshot instead of a live
	// recompute; the settlement side (ledger, payments, remaining) stays live below.
	// At issuance/backfill the snapshot equals the live values, so this changes no
	// displayed amount — it only keeps the document stable if bookings change later.
	// §11 legal fields (parties, tax note): an issued invoice shows them as frozen
	// at issuance, not current company/neighbor data, so editing Betriebsdaten or a
	// neighbor address later never alters an already-issued document. Legacy invoices
	// without a snapshot fall back to the live values.
	invIssuer := models.InvoiceParty{Name: company.Name, Address: company.Address, TaxID: company.TaxID, IBAN: company.IBAN}
	invRecipient := models.InvoiceParty{Name: neighbor.Name, Address: neighbor.Address, TaxID: neighbor.TaxID}
	invTaxNote := company.TaxNote
	invIBAN := company.IBAN // live for a draft or a legacy invoice without a snapshot
	if hasInvoice && invoice.Content != nil {
		c := invoice.Content
		invShowVAT = c.ShowVAT
		invRate = c.VATRate
		invNet = c.Net
		invUSt = c.VATAmount
		invBrutto = c.Gross
		invIssuer = c.Issuer
		invRecipient = c.Recipient
		invTaxNote = c.TaxNote
		invIBAN = c.Issuer.IBAN // frozen at issuance
	}
	view.InvIssuer = invIssuer
	view.InvRecipient = invRecipient
	view.InvTaxNote = invTaxNote
	view.InvIBAN = invIBAN
	// Integrity anchor of the frozen snapshot (shown short); empty for a legacy
	// invoice without a snapshot.
	if hasInvoice && invoice.Content != nil && invoice.Content.Hash != "" {
		h := invoice.Content.Hash
		if len(h) > 12 {
			h = h[:8] + "…" + h[len(h)-4:]
		}
		view.InvHash = h
	}
	// USt share contained in the (gross) payments already received, at the
	// invoice's rate.
	var invPaidUSt decimal.Decimal
	if invShowVAT && invRate.IsPositive() {
		rate := invRate.Div(decimal.NewFromInt(100))
		invPaidUSt = paidSum.Mul(rate).Div(decimal.NewFromInt(1).Add(rate)).Round(2)
	}
	view.InvShowVAT = invShowVAT
	view.InvRate = invRate
	view.InvNet = invNet
	view.InvUSt = invUSt
	view.InvBrutto = invBrutto
	// Amount still to pay: gross services, less credit notes (invCredits is
	// negative), less mutual Verrechnung, less payments.
	invRest := invBrutto.Add(invCredits).Add(ledgerSum).Sub(paidSum)
	// Scan-to-pay: show the EPC/GiroCode QR only for an issued invoice with an
	// issuer IBAN and a positive REMAINING amount (the /epc-qr.png endpoint encodes
	// that same remaining, so a partial payment/credit is reflected in the QR).
	view.HasEpcQR = hasInvoice && strings.TrimSpace(invIBAN) != "" && invRest.IsPositive()
	view.InvLedger = ledgerSum
	view.InvPaidUSt = invPaidUSt
	view.Documents = documents
	view.HasDocuments = len(documents) > 0
	// Abschläge (Nr. 54): listed with their own storno action while no
	// Schlussrechnung exists; afterwards they stay in the Belegverlauf.
	anzahlungen, err := s.store.ListAnzahlungen(r.Context(), year.ID, neighbor.ID)
	if err != nil {
		return belegView{}, err
	}
	anzSum, err := s.store.AnzahlungSum(r.Context(), year.ID, neighbor.ID)
	if err != nil {
		return belegView{}, err
	}
	view.Anzahlungen = anzahlungen
	view.AnzahlungSum = anzSum
	// Separate from "Today", which is the German display date on this page.
	view.TodayISO = time.Now().Format("2006-01-02")
	view.InvCredits = invCredits // negative sum of credit notes
	view.HasCredits = invCredits.IsNegative()
	view.InvRest = invRest
	// Skonto clause (Nr. 42): rendered from the FROZEN snapshot, so Beleg, PDF
	// and share link show the same promise and it never changes after
	// Festschreibung. No expiry check: what the issued document offered stays on
	// the issued document — the old time.Now() comparison also mixed a UTC
	// midnight DATE with local wall time and dropped the clause hours early.
	// Pre-snapshot invoices carry no clause (their PDF never had one either).
	if hasInvoice && invoice.Content != nil && invoice.Content.SkontoPct.IsPositive() && !invoice.Content.SkontoUntil.IsZero() {
		view.SkontoUntil = invoice.Content.SkontoUntil
		view.SkontoPct = invoice.Content.SkontoPct
	}
	// Due date + countdown for the invoice: same definition as the Mahnwesen list
	// (issue date + company payment term). Only meaningful while something is still
	// payable; the template shows "fällig am … (in N Tagen / seit N Tagen überfällig)".
	if hasInvoice && !invoice.IssuedOn.IsZero() && invRest.IsPositive() {
		term := company.EffectiveTermDays()
		due := invoice.IssuedOn.AddDate(0, 0, term)
		view.DueOn = due
		// Whole-day, DST-safe difference (shared with the dunning overdue count).
		days := calc.DaysBetween(time.Now(), due)
		view.DueDays = days // >0 days left, 0 today, <0 overdue
		if days < 0 {
			view.OverdueDays = -days
		}
	}
	// § 11: the recipient's UID/tax number is required on invoices over €10,000
	// gross. Soft reminder only — it never blocks issuing.
	view.InvNeedRecipientVATID = invBrutto.GreaterThan(decimal.NewFromInt(10000)) &&
		strings.TrimSpace(invRecipient.TaxID) == ""
	view.GrundTractors = gTractors
	view.GrundMachines = gMachines
	view.GrundCatalogReference = grundCatalogReference
	view.HasGrund = len(gTractors) > 0 || len(gMachines) > 0
	view.Bookings = bookings
	view.ShowGrund = r.URL.Query().Get("grundlage") == "1"
	view.Today = time.Now().Format("02.01.2006")
	return view, nil
}

// handleNeighborBeleg renders the authenticated Beleg page for one neighbor+year.
func (s *Server) handleNeighborBeleg(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r)
	if err != nil {
		s.notFound(w, r)
		return
	}
	neighbor, err := s.store.GetNeighbor(r.Context(), id)
	if err != nil {
		s.notFound(w, r)
		return
	}
	year, ok := s.resolveYear(w, r)
	if !ok {
		return
	}
	_, selected, err := requestedInvoiceID(r)
	if err != nil {
		s.invoiceRequestError(w, r, err)
		return
	}
	if selected || r.URL.Query().Get("rechnung") == "1" {
		invoice, err := s.requestInvoice(r, year.ID, neighbor.ID, false)
		if err == nil {
			s.renderInvoiceDocument(w, r, neighbor, year, invoice, invoicePublicLink{})
			return
		}
		if selected || !errors.Is(err, store.ErrNotFound) {
			s.invoiceRequestError(w, r, err)
			return
		}
	}
	view, err := s.buildBelegView(r, neighbor, year)
	if err != nil {
		s.serverError(w, "beleg", err)
		return
	}
	data := s.newPage(w, r, neighbor.Name+" · Beleg", "dashboard")
	if err := s.withYearSelector(r, data, year); err != nil {
		s.serverError(w, "beleg: year selector", err)
		return
	}
	view.bind(data)
	data["HasActiveInvoices"] = false
	for _, document := range view.Documents {
		if document.Kind == "invoice" && document.Status == "issued" {
			data["HasActiveInvoices"] = true
			break
		}
	}
	data["MailEnabled"] = s.cfg.MailEnabled()
	data["NeighborEmail"] = neighbor.Email
	if data["Feedback"], err = s.store.ListBelegFeedback(r.Context(), neighbor.ID, year.ID); err != nil {
		s.serverError(w, "beleg: feedback", err)
		return
	}
	// A freshly minted share link arrives via the one-time cookie (never a URL)
	// and is shown exactly once, on the page of the account it belongs to.
	token, err := s.onceCookieToken(w, r, shareOnceCookie, func(token string) (bool, error) {
		nID, yID, ok, err := s.store.ResolveBelegShare(r.Context(), store.HashToken(token))
		if errors.Is(err, store.ErrNotFound) {
			return false, nil
		}
		return ok && nID == neighbor.ID && yID == year.ID, err
	})
	if err != nil {
		s.serverError(w, "beleg new share", err)
		return
	}
	if token != "" {
		data["ShareToken"], data["ShareURL"] = token, s.absoluteURL(r, "/s/portal/"+token)
		data["ShareQRKey"] = shareQRKey(token)
	}
	// Self-service: list the Beleg's active public links (manage/revoke).
	if view.HasInvoice {
		if data["Shares"], err = s.store.ListBelegShares(r.Context(), neighbor.ID, year.ID); err != nil {
			s.serverError(w, "beleg: shares", err)
			return
		}
		data["ShareDayOptions"] = belegShareDayOptions
		data["ShareDefaultDays"] = belegShareDefaultDays
	}
	s.render(w, r, "beleg", data)
}

// Share tokens reuse the session-token primitives (Parkrr portal-link
// pattern): auth.NewToken mints the random RAW credential (hex → dot-free by
// construction; the dot marks legacy HMAC tokens) and store.HashToken puts
// only its SHA-256 hex into beleg_shares — a DB leak exposes no usable links.

// belegShareDayOptions is the single source of truth for the offered
// validities (Linkdauer): it renders the <select> AND validates the submitted
// value, so template and handler can never diverge.
var belegShareDayOptions = []int{7, 30, 90}

const belegShareDefaultDays = 30

func belegShareDays(v string) int {
	n, _ := strconv.Atoi(v)
	for _, d := range belegShareDayOptions {
		if n == d {
			return d
		}
	}
	return belegShareDefaultDays
}

// maxBelegShareTokenLen bounds the raw share token input so an oversized payload
// cannot drive unnecessary memory allocations or HMAC hashing on the public route (DoS defense).
const maxBelegShareTokenLen = 200

// shareOnceCookie carries a freshly minted raw share token from the create
// redirect to exactly one authenticated render — instead of a ?share= query
// parameter, which would park a bearer credential in browser history and any
// URL-shaped sink. Read-and-cleared on first use; short-lived either way.
const shareOnceCookie = "treckrr_share_once"

// shareQRCookie lets the authenticated QR image request encode the newly
// created raw link without ever putting that bearer token into a request URL.
const shareQRCookie = "treckrr_share_qr"

// verifyLegacyBelegShare validates a pre-0038 HMAC share token (signature +
// baked-in expiry). Kept so links minted before the DB-backed scheme keep
// working until they expire; new tokens are dot-free and resolve via the DB.
func (s *Server) verifyLegacyBelegShare(token string) (neighborID, yearID int64, ok bool) {
	if len(token) > maxBelegShareTokenLen {
		return 0, 0, false
	}
	parts := strings.SplitN(token, ".", 2)
	if len(parts) != 2 {
		return 0, 0, false
	}
	pb, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return 0, 0, false
	}
	payload := string(pb)
	mac := hmac.New(sha256.New, []byte(s.cfg.SessionSecret))
	mac.Write([]byte("belegshare:" + payload))
	want := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	if !hmac.Equal([]byte(want), []byte(parts[1])) {
		return 0, 0, false
	}
	var exp int64
	if _, err := fmt.Sscanf(payload, "%d:%d:%d", &neighborID, &yearID, &exp); err != nil {
		return 0, 0, false
	}
	if time.Now().Unix() > exp {
		return 0, 0, false
	}
	return neighborID, yearID, true
}

// handleBelegShareCreate mints a public link for a neighbor's Beleg — only once
// the invoice is festgeschrieben, so a public URL never exposes draft/live data.
func (s *Server) handleBelegShareCreate(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r)
	if err != nil {
		s.notFound(w, r)
		return
	}
	neighbor, err := s.store.GetNeighbor(r.Context(), id)
	if err != nil {
		s.notFound(w, r)
		return
	}
	year, ok := s.resolveYear(w, r)
	if !ok {
		return
	}
	invoice, err := s.requestInvoice(r, year.ID, neighbor.ID, true)
	if err != nil {
		s.invoiceRequestError(w, r, err)
		return
	}
	// Self-service: the owner picks the validity; the raw token exists only in
	// this redirect (the DB keeps just its hash).
	days := belegShareDays(strings.TrimSpace(r.FormValue("days")))
	raw, err := auth.NewToken()
	if err != nil {
		s.serverError(w, "share create: token", err)
		return
	}
	hash := store.HashToken(raw)
	expires := time.Now().Add(time.Duration(days) * 24 * time.Hour)
	createdBy := ""
	if u := userFromCtx(r); u != nil { // behind s.auth — no need to re-resolve the session
		createdBy = u.Username
	}
	if _, err := s.store.CreateInvoiceBelegShare(r.Context(), hash, neighbor.ID, year.ID, invoice.ID, expires, createdBy); err != nil {
		s.serverError(w, "share create: store", err)
		return
	}
	s.audit(r, "beleg_share", "neighbor", neighbor.ID,
		neighbor.Name+" · "+s.yearLabel(r, year.ID)+" · gültig "+itoa64(int64(days))+" Tage (bis "+expires.Format("02.01.2006")+")")
	// One-time cookie, not a query parameter: the raw token must never enter a
	// URL (browser history, Referer). setCookie enforces HttpOnly + Lax.
	s.setCookie(w, r, &http.Cookie{Name: shareOnceCookie, Value: raw, MaxAge: 60})
	s.setCookie(w, r, &http.Cookie{Name: shareQRCookie, Value: raw, MaxAge: 300})
	redirect(w, r, invoiceDocumentURL(invoice))
}

// handleBelegShareQR renders the freshly created portal link without exposing
// the raw bearer token in this endpoint's URL or access log.
func (s *Server) handleBelegShareQR(w http.ResponseWriter, r *http.Request) {
	token, ok := s.shareQRToken(r, shareQRCookie)
	if !ok {
		s.notFound(w, r)
		return
	}
	if _, _, ok, err := s.store.ResolveBelegShare(r.Context(), store.HashToken(token)); err != nil || !ok {
		s.notFound(w, r)
		return
	}
	png, err := qrPNG(s.absoluteURL(r, "/s/portal/"+token))
	if err != nil {
		s.serverError(w, "share qr", err)
		return
	}
	w.Header().Set("Content-Type", "image/png")
	w.Header().Set("Cache-Control", "no-store")
	if r.URL.Query().Get("download") == "1" {
		w.Header().Set("Content-Disposition", `attachment; filename="Treckrr-Portal-QR.png"`)
	}
	_, _ = w.Write(png)
}

// handleBelegShareRevoke deletes (revokes) one public link — the self-service
// counterpart to create. Idempotent; scoped to the neighbor in the path.
func (s *Server) handleBelegShareRevoke(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r)
	if err != nil {
		s.notFound(w, r)
		return
	}
	year, ok := s.resolveYear(w, r)
	if !ok {
		return
	}
	invoice, err := s.requestInvoice(r, year.ID, id, false)
	if err != nil {
		s.invoiceRequestError(w, r, err)
		return
	}
	shareID := formInt64(r, "share_id")
	if shareID <= 0 {
		s.badRequest(w, "Die Anfrage konnte nicht verarbeitet werden — bitte die Seite neu laden und erneut versuchen.")
		return
	}
	revoked, err := s.store.RevokeInvoiceBelegShare(r.Context(), shareID, id, year.ID, invoice.ID)
	if err != nil {
		s.serverError(w, "share revoke", err)
		return
	}
	if revoked {
		s.audit(r, "beleg_share_revoke", "neighbor", id, s.neighborName(r, id)+" · "+s.yearLabel(r, year.ID)+" · Link gelöscht")
		s.setFlash(w, r, "success", "Öffentlicher Link gelöscht — er ist ab sofort ungültig.")
	} else {
		s.setFlash(w, r, "info", "Der Link war bereits gelöscht oder abgelaufen.")
	}
	redirect(w, r, invoiceDocumentURL(invoice))
}

// handleSharedBeleg renders the read-only public Beleg for a valid share token.
// Unauthenticated (so the layout drops all chrome) and gated on a festgeschriebene
// invoice; anything else 404s so a token can't probe live data.
func (s *Server) handleSharedBeleg(w http.ResponseWriter, r *http.Request) {
	shareID, nID, yID, invoiceID, token, ok := s.resolvePortalShare(w, r)
	if !ok {
		return
	}
	invoice, err := s.store.GetInvoiceDocument(r.Context(), invoiceID)
	if err != nil || invoice.Kind != "invoice" || invoice.Status != "issued" ||
		invoice.NeighborID != nID || invoice.BillingYearID != yID || invoice.Content == nil {
		s.notFound(w, r)
		return
	}
	year, err := s.store.GetBillingYear(r.Context(), yID)
	if err != nil {
		s.notFound(w, r)
		return
	}
	if err := s.store.RecordBelegShareEvent(r.Context(), shareID, nID, yID, "access"); err != nil {
		s.serverError(w, "shared beleg: event", err)
		return
	}
	// Public output contains neither current neighbor fields nor annual data.
	neighbor := &models.Neighbor{ID: nID, Name: invoice.Content.Recipient.Name}
	s.renderInvoiceDocument(w, r, neighbor, year, invoice, invoicePublicLink{Base: "/s/portal/" + token, Feedback: shareID != 0})
}

// handleBelegPDF serves the festgeschriebene Rechnung as a server-rendered PDF —
// consistent and archivable regardless of the viewer's browser. Only for an issued
// invoice (which has a frozen snapshot to render from).
func (s *Server) handleBelegPDF(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r)
	if err != nil {
		s.notFound(w, r)
		return
	}
	neighbor, err := s.store.GetNeighbor(r.Context(), id)
	if err != nil {
		s.notFound(w, r)
		return
	}
	year, ok := s.resolveYear(w, r)
	if !ok {
		return
	}
	iv, err := s.requestInvoice(r, year.ID, neighbor.ID, false)
	if err != nil {
		s.invoiceRequestError(w, r, err)
		return
	}
	view, err := s.loadInvoiceDocumentView(r.Context(), iv)
	if err != nil {
		s.invoiceRequestError(w, r, err)
		return
	}
	blob, err := s.documents().invoicePDF(view)
	if err != nil {
		s.serverError(w, "beleg pdf", err)
		return
	}
	w.Header().Set("Content-Type", "application/pdf")
	w.Header().Set("Content-Disposition", `inline; filename="Rechnung_`+sanitizeFilename(iv.Number)+`.pdf"`)
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(blob)
}

// absoluteURL builds a full URL for path from the request, honoring a TLS proxy.
// The scheme comes from cookieSecure, which only believes X-Forwarded-Proto when
// TRUST_PROXY is on AND the direct peer is inside TRUSTED_PROXIES — the same gate
// the Secure cookie flag uses. It previously read the header unconditionally, so
// any client could flip the scheme of a rendered link by sending it.
func (s *Server) absoluteURL(r *http.Request, path string) string {
	scheme := "http"
	if r.TLS != nil || s.cookieSecure(r) {
		scheme = "https"
	}
	return scheme + "://" + r.Host + path
}

// handleBelegEmail sends the festgeschriebene Rechnung PDF to the neighbor's
// e-mail. Requires SMTP configured, a neighbor e-mail, and an issued invoice.
func (s *Server) handleBelegEmail(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r)
	if err != nil {
		s.notFound(w, r)
		return
	}
	neighbor, err := s.store.GetNeighbor(r.Context(), id)
	if err != nil {
		s.notFound(w, r)
		return
	}
	year, ok := s.resolveYear(w, r)
	if !ok {
		return
	}
	back := "/neighbors/" + itoa64(id) + "/beleg?year=" + itoa64(year.ID)
	if !s.cfg.MailEnabled() {
		s.setFlash(w, r, "error", "E-Mail-Versand ist nicht konfiguriert (SMTP_HOST/SMTP_FROM).")
		redirect(w, r, back)
		return
	}
	if strings.TrimSpace(neighbor.Email) == "" {
		s.setFlash(w, r, "error", "Für "+neighbor.Name+" ist keine E-Mail-Adresse hinterlegt.")
		redirect(w, r, back)
		return
	}
	iv, err := s.requestInvoice(r, year.ID, neighbor.ID, true)
	if err != nil {
		s.invoiceRequestError(w, r, err)
		return
	}
	back = invoiceDocumentURL(iv)
	// PDF render, the intent write and one bounded SMTP attempt must all fit
	// before the redirect; the global 30s WriteTimeout is shorter than that.
	extendWriteDeadline(w, 2*store.MailDeliveryBudget)
	company, err := s.store.GetCompany(r.Context())
	if err != nil {
		s.serverError(w, "beleg email: company", err)
		return
	}
	view, err := s.loadInvoiceDocumentView(r.Context(), iv)
	if err != nil {
		s.invoiceRequestError(w, r, err)
		return
	}
	document, err := s.documents().invoiceMail(company, *neighbor, year.ID, view)
	if err != nil {
		s.serverError(w, "beleg email: document", err)
		return
	}
	intent, created, err := s.store.CreateMailIntent(r.Context(), document.Outbox)
	if err != nil {
		slog.Error("beleg email intent failed", "neighbor", neighbor.ID, "err", sanitizeLog(err.Error()))
		s.setFlash(w, r, "error", "Versand fehlgeschlagen.")
		redirect(w, r, back)
		return
	}
	status := intent.Status
	if created {
		status, created, err = s.store.AttemptMail(r.Context(), intent,
			func(ctx context.Context, messageID, to, subject, body, attName, attType string, attData []byte) error {
				return mail.SendWithMessageID(ctx, s.cfg, to, subject, body, []mail.Attachment{{
					Filename: attName, ContentType: attType, Data: attData,
				}}, messageID)
			})
		if err != nil {
			slog.Error("beleg email attempt failed", "neighbor", neighbor.ID, "err", sanitizeLog(err.Error()))
			s.setFlash(w, r, "error", "Versandstatus konnte nicht gespeichert werden. Bitte im Audit-Log prüfen.")
			redirect(w, r, back)
			return
		}
	}
	switch status {
	case store.MailStatusSent:
		if created {
			s.sendMailCopyAsync(r.Context(), company, document.Subject, document.Body, []mail.Attachment{document.Attachment})
			s.setFlash(w, r, "success", "Rechnung an "+neighbor.Email+" gesendet.")
		} else {
			s.setFlash(w, r, "success", "Rechnung wurde bereits per E-Mail versendet.")
		}
	case store.MailStatusPending, store.MailStatusSending:
		metrics.Inc(metrics.MailFailed)
		s.setFlash(w, r, "error", "Versand fehlgeschlagen — ein erneuter Versuch wurde eingeplant (automatisch, mit Protokoll im Audit-Log).")
	case store.MailStatusAmbiguous:
		metrics.Inc(metrics.MailFailed)
		s.setFlash(w, r, "error", "Zustellung unklar — keine automatische Wiederholung. Bitte Empfänger und Audit-Log prüfen.")
	case store.MailStatusHeld:
		s.setFlash(w, r, "error", heldMailFlash)
	default:
		metrics.Inc(metrics.MailFailed)
		s.setFlash(w, r, "error", "Versand endgültig fehlgeschlagen. Bitte im Audit-Log prüfen.")
	}
	redirect(w, r, back)
}

// handleBelegMarkSent records that this neighbor's Beleg was handed over/sent, so
// the page can show "zuletzt versendet am …". Manual channel; the e-mail feature
// records its own send with channel "e-mail".
func (s *Server) handleBelegMarkSent(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r)
	if err != nil {
		s.notFound(w, r)
		return
	}
	neighbor, err := s.store.GetNeighbor(r.Context(), id)
	if err != nil {
		s.notFound(w, r)
		return
	}
	year, ok := s.resolveYear(w, r)
	if !ok {
		return
	}
	invoice, err := s.requestInvoice(r, year.ID, neighbor.ID, true)
	if err != nil {
		s.invoiceRequestError(w, r, err)
		return
	}
	if err := s.store.RecordInvoiceBelegSend(r.Context(), year.ID, neighbor.ID, invoice.ID, "manuell"); err != nil {
		s.serverError(w, r.URL.Path, err)
		return
	}
	s.audit(r, "beleg_sent", "neighbor", neighbor.ID, neighbor.Name+" · "+s.yearLabel(r, year.ID)+" (manuell)")
	// A manual mark is a reversible note — offer a one-click Undo in the toast.
	s.setFlashUndo(w, r, "success", "Als versendet markiert.",
		"/neighbors/"+itoa64(id)+"/beleg/unsend?year="+itoa64(year.ID)+"&invoice_id="+itoa64(invoice.ID))
	redirect(w, r, invoiceDocumentURL(invoice))
}

// handleBelegUnsend reverses the most recent MANUAL "als versendet" mark — the Undo
// action from the mark-sent toast. It only removes a manual note, never an e-mail or
// Mahnung send record.
func (s *Server) handleBelegUnsend(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r)
	if err != nil {
		s.notFound(w, r)
		return
	}
	neighbor, err := s.store.GetNeighbor(r.Context(), id)
	if err != nil {
		s.notFound(w, r)
		return
	}
	year, ok := s.resolveYear(w, r)
	if !ok {
		return
	}
	invoice, err := s.requestInvoice(r, year.ID, neighbor.ID, true)
	if err != nil {
		s.invoiceRequestError(w, r, err)
		return
	}
	undone, err := s.store.DeleteLatestManualInvoiceBelegSend(r.Context(), year.ID, neighbor.ID, invoice.ID)
	switch {
	case err != nil:
		s.flashFailure(w, r, "Rückgängig machen fehlgeschlagen.", err)
	case undone:
		s.audit(r, "beleg_unsent", "neighbor", neighbor.ID, neighbor.Name+" · "+s.yearLabel(r, year.ID)+" (manuell)")
		s.setFlash(w, r, "success", "Versendet-Markierung entfernt.")
	default: // nothing manual to undo (e.g. only an e-mail send exists)
		s.setFlash(w, r, "info", "Keine manuelle Markierung zum Entfernen.")
	}
	redirect(w, r, invoiceDocumentURL(invoice))
}

// handleInvoiceConfirm renders the pre-issuance confirmation: the § 11 checklist
// and, when complete, the frozen-snapshot preview with the festschreiben button.
func (s *Server) handleInvoiceConfirm(w http.ResponseWriter, r *http.Request) {
	neighborID, err := pathID(r)
	if err != nil {
		s.notFound(w, r)
		return
	}
	yearID := formInt64(r, "year")
	if yearID <= 0 {
		s.badRequest(w, "Die Anfrage konnte nicht verarbeitet werden — bitte die Seite neu laden und erneut versuchen.")
		return
	}
	year, err := s.store.GetBillingYear(r.Context(), yearID)
	if err != nil {
		s.notFound(w, r)
		return
	}
	back := fmt.Sprintf("/neighbors/%d/beleg?year=%d", neighborID, yearID)
	neighbor, err := s.store.GetNeighbor(r.Context(), neighborID)
	if err != nil {
		s.notFound(w, r)
		return
	}
	content, err := s.store.BuildPendingInvoiceContent(r.Context(), yearID, neighborID)
	if errors.Is(err, store.ErrNoPendingEntries) {
		s.setFlash(w, r, "info", "Keine neuen Leistungen zum Festschreiben vorhanden.")
		redirect(w, r, back)
		return
	}
	if err != nil {
		s.serverError(w, "invoice confirm: build", err)
		return
	}
	data := s.newPage(w, r, neighbor.Name+" · Festschreiben", "dashboard")
	data["Neighbor"] = neighbor
	data["Year"] = year
	data["Checks"] = content.MandatoryChecks()
	data["CanIssue"] = len(content.MissingMandatory()) == 0
	data["Content"] = content
	data["BackURL"] = back
	data["Today"] = time.Now().Format("2006-01-02")
	s.render(w, r, "invoice_confirm", data)
}

// msgInvoiceContentChanged is shown with the refreshed preview when the content
// to be festgeschrieben no longer matches what the operator confirmed.
const msgInvoiceContentChanged = "Die Buchungen haben sich seit der Vorschau geändert — bitte die aktualisierte Vorschau prüfen und erneut festschreiben."

// handleInvoiceIssue assigns and stores a sequential invoice number for a
// neighbor+year (fixed once), then shows the Beleg in Rechnung mode.
func (s *Server) handleInvoiceIssue(w http.ResponseWriter, r *http.Request) {
	neighborID, err := pathID(r)
	if err != nil {
		s.notFound(w, r)
		return
	}
	if err := r.ParseForm(); err != nil {
		s.badRequest(w, "Die Anfrage konnte nicht verarbeitet werden — bitte die Seite neu laden und erneut versuchen.")
		return
	}
	yearID := s.yearIDFromForm(r)
	if yearID <= 0 {
		s.badRequest(w, "Die Anfrage konnte nicht verarbeitet werden — bitte die Seite neu laden und erneut versuchen.")
		return
	}
	if s.tooLong(
		w, r, "Rechnungsdatum", r.FormValue("issued_on"), 50,
	) {
		redirect(w, r, fmt.Sprintf("/neighbors/%d/beleg?year=%d", neighborID, yearID))
		return
	}
	year, err := s.store.GetBillingYear(r.Context(), yearID)
	if err != nil {
		s.serverError(w, "invoice: year", err)
		return
	}
	member, err := s.store.NeighborInYear(r.Context(), yearID, neighborID)
	if err != nil {
		s.serverError(w, "invoice: membership", err)
		return
	}
	if !member {
		s.setFlash(w, r, "error", "Nachbar ist in diesem Abrechnungsjahr nicht vorhanden.")
		redirect(w, r, neighborURL(neighborID, yearID))
		return
	}
	if !s.requireOpenYear(w, r, yearID, fmt.Sprintf("/neighbors/%d/beleg?year=%d", neighborID, yearID)) {
		return
	}
	// A formal Rechnung needs a sender: don't fix an invoice number against empty
	// Betriebsdaten — send the user to fill them in first.
	company, err := s.store.GetCompany(r.Context())
	if err != nil || strings.TrimSpace(company.Name) == "" {
		s.setFlash(w, r, "error", "Bitte zuerst die Betriebsdaten (Absender) ausfüllen.")
		redirect(w, r, fmt.Sprintf("/neighbors/%d/beleg?year=%d", neighborID, yearID))
		return
	}
	// Rechnungsdatum (Nr. 48): optional; empty = today. The store validates the
	// § 11 sequence under its numbering lock.
	var issuedOn time.Time
	if raw := strings.TrimSpace(r.FormValue("issued_on")); raw != "" {
		d, perr := time.Parse("2006-01-02", raw)
		if perr != nil {
			s.setFlash(w, r, "error", "Ungültiges Rechnungsdatum.")
			redirect(w, r, fmt.Sprintf("/neighbors/%d/beleg?year=%d", neighborID, yearID))
			return
		}
		issuedOn = d
	}
	// The number is bound to the content the operator confirmed: the confirm page
	// posts the preview's content hash, and a mismatch (a booking added, edited
	// or voided since, possibly by another session or an offline replay) shows
	// the preview again instead of freezing lines nobody looked at.
	confirmedHash := strings.TrimSpace(r.FormValue("content_hash"))
	confirmURL := fmt.Sprintf("/neighbors/%d/invoice/confirm?year=%d", neighborID, yearID)
	// The source-bound confirmation hash is rechecked under the account lock.
	// An exact retry is resolved by the store before looking for new work.
	if confirmedHash == "" {
		s.setFlash(w, r, "error", msgInvoiceContentChanged)
		redirect(w, r, confirmURL)
		return
	}
	// The store re-checks the hash under the account lock, closing the window
	// between the check above and the numbering.
	iv, err := s.store.IssueInvoiceConfirmed(r.Context(), yearID, neighborID, year.Year, issuedOn, confirmedHash)
	if errors.Is(err, store.ErrInvoiceContentChanged) || errors.Is(err, store.ErrNoPendingEntries) {
		s.setFlash(w, r, "error", msgInvoiceContentChanged)
		redirect(w, r, confirmURL)
		return
	}
	if err != nil {
		msg := "Rechnung konnte nicht ausgestellt werden."
		if errors.Is(err, store.ErrIssueDateInvalid) {
			msg = "Rechnungsdatum unzulässig: nicht in der Zukunft und nicht vor dem jüngsten Dokument des Jahres."
		}
		if errors.Is(err, store.ErrGutschriftTooLarge) {
			msg = "Bereits erteilte Gutschriften übersteigen die Rechnungssumme — bitte zuerst die Gutschrift stornieren."
		}
		s.setFlash(w, r, "error", msg)
		redirect(w, r, fmt.Sprintf("/neighbors/%d/beleg?year=%d", neighborID, yearID))
		return
	}
	s.setFlash(w, r, "success", "Rechnung "+iv.Number+" ausgestellt."+s.kuIssueNote(r, company, iv.IssuedOn.Year()))
	redirect(w, r, invoiceDocumentURL(iv))
}

// handleInvoiceStorno cancels the active invoice (issues a Storno document and
// marks the original canceled), which unlocks the neighbor's bookings again.
func (s *Server) handleInvoiceStorno(w http.ResponseWriter, r *http.Request) {
	neighborID, err := pathID(r)
	if err != nil {
		s.notFound(w, r)
		return
	}
	if err := r.ParseForm(); err != nil {
		s.badRequest(w, "Die Anfrage konnte nicht verarbeitet werden — bitte die Seite neu laden und erneut versuchen.")
		return
	}
	yearID := s.yearIDFromForm(r)
	if yearID <= 0 {
		s.badRequest(w, "Die Anfrage konnte nicht verarbeitet werden — bitte die Seite neu laden und erneut versuchen.")
		return
	}
	back := fmt.Sprintf("/neighbors/%d/beleg?year=%d", neighborID, yearID)
	if !s.requireOpenYear(w, r, yearID, back) {
		return
	}
	reason := trimmed(r, "reason")
	if s.tooLong(w, r, "Grund", reason, maxNoteLen) {
		redirect(w, r, back)
		return
	}
	invoice, err := s.requestInvoice(r, yearID, neighborID, true)
	if err != nil {
		s.invoiceRequestError(w, r, err)
		return
	}
	sv, err := s.store.StornoInvoiceByID(r.Context(), yearID, neighborID, invoice.ID, reason)
	switch {
	case errors.Is(err, store.ErrNotFound):
		s.setFlash(w, r, "error", "Keine aktive Rechnung zum Stornieren.")
	case err != nil:
		s.flashFailure(w, r, "Storno fehlgeschlagen.", err)
	default:
		// Attached credit notes were reversed by their own storno documents in
		// the same transaction; name them so the operator knows what to hand over.
		msg := "Rechnung storniert (" + sv.Number + ")."
		if reversed := s.reversedCreditNumbers(r, yearID, neighborID, sv); len(reversed) > 0 {
			msg += " Gutschrift-Stornos: " + strings.Join(reversed, ", ") + "."
		}
		s.setFlash(w, r, "success", msg+" Die Positionen dieser Rechnung sind wieder bearbeitbar.")
	}
	redirect(w, r, back)
}

// reversedCreditNumbers names the storno documents issued today for credit
// notes attached to the invoice that invoiceStorno reverses — the extra
// documents StornoInvoice writes in the same transaction. Best-effort: it only
// feeds the success message.
func (s *Server) reversedCreditNumbers(r *http.Request, yearID, neighborID int64, invoiceStorno models.Invoice) []string {
	if invoiceStorno.ReferencesInvoiceID == nil {
		return nil
	}
	docs, err := s.store.ListInvoiceDocuments(r.Context(), yearID, neighborID)
	if err != nil {
		return nil
	}
	credits := map[int64]bool{}
	for _, d := range docs {
		if d.Kind == "gutschrift" && d.ReferencesInvoiceID != nil && *d.ReferencesInvoiceID == *invoiceStorno.ReferencesInvoiceID {
			credits[d.ID] = true
		}
	}
	var out []string
	for _, d := range docs {
		if d.Kind == "storno" && d.ReferencesInvoiceID != nil && credits[*d.ReferencesInvoiceID] &&
			d.IssuedOn.Equal(invoiceStorno.IssuedOn) {
			out = append(out, d.Number)
		}
	}
	return out
}

// handleInvoiceGutschrift issues a credit note (§ 16 UStG Entgeltminderung, e.g. a
// Skonto) reducing the active invoice by a gross amount. The original stays active.
func (s *Server) handleInvoiceGutschrift(w http.ResponseWriter, r *http.Request) {
	neighborID, err := pathID(r)
	if err != nil {
		s.notFound(w, r)
		return
	}
	if err := r.ParseForm(); err != nil {
		s.badRequest(w, "Die Anfrage konnte nicht verarbeitet werden — bitte die Seite neu laden und erneut versuchen.")
		return
	}
	yearID := s.yearIDFromForm(r)
	if yearID <= 0 {
		s.badRequest(w, "Die Anfrage konnte nicht verarbeitet werden — bitte die Seite neu laden und erneut versuchen.")
		return
	}
	back := fmt.Sprintf("/neighbors/%d/beleg?year=%d&rechnung=1", neighborID, yearID)
	invoiceID, selected, err := requestedInvoiceID(r)
	if err != nil {
		s.invoiceRequestError(w, r, err)
		return
	}
	if selected {
		// Keep validation redirects document-specific without looking up an
		// invoice before rejecting oversized input. The destination and the
		// write path below still verify the route account and document.
		back = fmt.Sprintf(
			"/neighbors/%d/beleg?year=%d&invoice_id=%d",
			neighborID,
			yearID,
			invoiceID,
		)
	}
	if s.tooLong(
		w, r, "Betrag", r.FormValue("amount"), maxDecimalLen,
	) {
		redirect(w, r, back)
		return
	}
	if !s.requireOpenYear(w, r, yearID, back) {
		return
	}
	note := trimmed(r, "note")
	if s.tooLong(w, r, "Grund", note, maxNoteLen) {
		redirect(w, r, back)
		return
	}
	amount := formDecimal(r, "amount").Abs()
	if msg := moneyInputError(r.FormValue("amount"), amount); msg != "" {
		s.setFlash(w, r, "error", msg)
		redirect(w, r, back)
		return
	}
	invoice, err := s.requestInvoice(r, yearID, neighborID, true)
	if err != nil {
		s.invoiceRequestError(w, r, err)
		return
	}
	back = invoiceDocumentURL(invoice)
	gv, err := s.store.GutschriftInvoiceByID(r.Context(), yearID, neighborID, invoice.ID, amount, note)
	switch {
	case errors.Is(err, store.ErrNotFound):
		s.setFlash(w, r, "error", "Keine aktive Rechnung für eine Gutschrift.")
	case errors.Is(err, store.ErrGutschriftTooLarge):
		s.setFlash(w, r, "error", "Die Gutschrift übersteigt den offenen Rechnungsbetrag.")
	case err != nil:
		s.flashFailure(w, r, "Gutschrift fehlgeschlagen – bitte einen Betrag größer 0 angeben.", err)
	default:
		s.setFlash(w, r, "success", "Gutschrift "+gv.Number+" erstellt.")
	}
	redirect(w, r, back)
}

// handleInvoiceEpcQR serves the EPC069-12 ("GiroCode") QR as a PNG so the printed
// invoice can carry a scan-to-pay code. Only when an active invoice exists, an
// issuer IBAN is set (frozen, else live) and the gross is positive.
func (s *Server) handleInvoiceEpcQR(w http.ResponseWriter, r *http.Request) {
	neighborID, err := pathID(r)
	if err != nil {
		s.notFound(w, r)
		return
	}
	yearID := formInt64(r, "year")
	if yearID <= 0 {
		s.badRequest(w, "Ungültige Anfrage")
		return
	}
	invoice, err := s.requestInvoice(r, yearID, neighborID, true)
	if err != nil {
		s.invoiceRequestError(w, r, err)
		return
	}
	s.writeInvoiceEpcQR(w, r, invoice)
}

// writeInvoiceEpcQR writes the payment code of the invoice's open amount, the
// same for the invoice and its reminders, or 404 for an invoice without one.
func (s *Server) writeInvoiceEpcQR(w http.ResponseWriter, r *http.Request, invoice models.Invoice) {
	remaining, err := s.store.InvoiceDocumentRemaining(r.Context(), invoice.ID)
	if errors.Is(err, store.ErrNotFound) {
		s.notFound(w, r)
		return
	}
	if err != nil {
		s.serverError(w, "invoice qr: remaining", err)
		return
	}
	view, err := newInvoiceDocumentView(invoice, remaining)
	if err != nil || !view.HasEpcQR {
		s.notFound(w, r)
		return
	}
	png, err := qrPNG(view.paymentCode())
	if err != nil {
		s.serverError(w, "invoice qr", err)
		return
	}
	w.Header().Set("Content-Type", "image/png")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(png)
}

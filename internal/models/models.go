// Package models holds the domain types shared across the application.
package models

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"time"

	"github.com/shopspring/decimal"

	"github.com/d0linger/treckrr/internal/money"
)

// Units that the application writes itself. They live here because both the
// handlers and the store need them — the recurring runner books the companion of
// a series without a request in sight.
const (
	UnitMannstunde = "Mannstunde" // a helper's hours
	UnitPauschale  = "Pauschale"
	UnitAnfahrt    = "Anfahrt"
	UnitKm         = "km"
)

// KnownUnits are those and the ones that the booking form offers. Any other unit
// was typed by the operator and may name a person.
var KnownUnits = []string{"h", "ha", "Ballen", "m³", "Fuhre", "t", UnitMannstunde, UnitPauschale, UnitAnfahrt, UnitKm}

// maxIdempotencyKeyLen mirrors the handlers' length validation for a submitted
// idempotency key, so a derived key can never exceed what the same validation
// would have accepted.
const maxIdempotencyKeyLen = 100

// CompanionKey derives the companion booking's idempotency key from the machine
// booking's key ("" stays "" — online submits carry no key). Deterministic, so a
// replayed pair resolves to the same two keys.
//
// A base that would not fit the column with the suffix is HASHED rather than
// truncated: truncation is not injective, and the pair it collapses is exactly
// the dangerous one — CompanionKey(x) == CompanionKey(x+"-p") at the limit, so
// the companion's insert would conflict with the machine row inserted moments
// earlier in the same transaction and the row would commit half-booked. Keys
// the client actually sends are 36-character UUIDs, so the suffix path (and
// with it every key already sitting in an offline queue) is unchanged.
func CompanionKey(base string) string {
	if base == "" {
		return ""
	}
	if len(base) > maxIdempotencyKeyLen-2 {
		sum := sha256.Sum256([]byte(base))
		return "p:" + hex.EncodeToString(sum[:])
	}
	return base + "-p"
}

// RecurCompanion is the helper carried by a series alongside its machine
// booking — the frozen counterpart of the person picked on the booking form.
// The rate is frozen like every other rate in the template (a series repeats
// the booking it was made from, not today's master data); the person id is
// re-checked at run time, since a helper record can be removed once the
// booking that referenced it is gone.
type RecurCompanion struct {
	// EntryID identifies the source component while a new series is captured.
	EntryID  int64           `json:"entry_id,omitempty"`
	PersonID int64           `json:"person_id"`
	Name     string          `json:"name"`
	Rate     decimal.Decimal `json:"rate"`
	// Hours freezes explicitly entered helper hours; zero keeps legacy same-hours behavior.
	Hours decimal.Decimal `json:"hours,omitempty"`
}

// RecurTemplate is the booking blueprint a recurring rule stores (JSON). It mirrors
// the fields CreateEntry needs; Cost is stored for display and recomputed on create.
type RecurTemplate struct {
	Unit                string          `json:"unit"`
	Quantity            decimal.Decimal `json:"quantity"`
	UnitPrice           decimal.Decimal `json:"unit_price"`
	Hours               decimal.Decimal `json:"hours"`
	HourlyRate          decimal.Decimal `json:"hourly_rate"`
	FuelAdjustmentLabel string          `json:"fuel_adjustment_label,omitempty"`
	FuelAdjustmentPerH  decimal.Decimal `json:"fuel_adjustment_per_h,omitempty"`
	PriceTermLabel      string          `json:"price_term_label,omitempty"`
	PriceTermPct        decimal.Decimal `json:"price_term_pct,omitempty"`
	PriceTermPerH       decimal.Decimal `json:"price_term_per_h,omitempty"`
	Cost                decimal.Decimal `json:"cost"`
	GespannID           *int64          `json:"gespann_id,omitempty"`
	TractorID           *int64          `json:"tractor_id,omitempty"`
	LoadLevelID         *int64          `json:"load_level_id,omitempty"`
	MachineIDs          []int64         `json:"machine_ids,omitempty"`
	TractorLabel        string          `json:"tractor_label"`
	LoadLabel           string          `json:"load_label"`
	MachineLabels       string          `json:"machine_labels"`
	TaskLabel           string          `json:"task_label"`
	Note                string          `json:"note"`
	// PersonID attributes the booking ITSELF to a helper — set when the series
	// was made from a Mannstunden booking. Dropped before this existed, so every
	// occurrence of such a series lost the attribution the source booking had.
	PersonID *int64 `json:"person_id,omitempty"`
	// Companion is the helper booked ALONGSIDE this (machine) booking, mirroring
	// the person selected on the booking form. nil for a series without one.
	Companion *RecurCompanion `json:"companion,omitempty"`
	// Companions preserves all explicitly selected helpers; nil reads legacy Companion.
	Companions []RecurCompanion `json:"companions,omitempty"`
	// PersonName keeps a free-text or historical primary worker name unchanged.
	PersonName string `json:"person_name,omitempty"`
	// LedgerBooking repeats the frozen counterclaim independently of own usage.
	LedgerBooking *LedgerBooking `json:"ledger_booking,omitempty"`
	Incoming      bool           `json:"incoming,omitempty"`
}

// Summary renders a one-line human description of the recurring booking.
func (t RecurTemplate) Summary() string {
	if t.LedgerBooking != nil {
		prefix := "Ich verrechne · "
		if t.Incoming {
			prefix = "Nachbar verrechnet · "
		}
		return prefix + t.LedgerBooking.Summary()
	}
	label := t.TaskLabel
	if label == "" {
		label = t.Note
	}
	if label == "" {
		label = "Buchung"
	}
	if t.Unit != "" && t.Unit != "h" {
		return label + " · " + t.Quantity.String() + " " + t.Unit
	}
	out := label + " · " + t.Hours.String() + " h"
	if len(t.Companions) > 0 {
		names := make([]string, 0, len(t.Companions))
		for _, companion := range t.Companions {
			names = append(names, companion.Name)
		}
		out += " · mit " + strings.Join(names, ", ")
	} else if t.Companion != nil {
		out += " · mit " + t.Companion.Name
	}
	return out
}

// RecurringEntry is a stored recurring-booking rule.
type RecurringEntry struct {
	ID           int64
	NeighborID   int64
	NeighborName string // joined for display
	Template     RecurTemplate
	IntervalKind string
	NextRun      time.Time
	EndsOn       *time.Time
	Upcoming     []time.Time
	Active       bool
	CreatedAt    time.Time
	LastRunAt    *time.Time
	// LastError is why the rule is currently waiting ('' when it last ran
	// cleanly), LastErrorAt since when.
	LastError   string
	LastErrorAt *time.Time
	// Unreadable marks a rule whose stored template cannot be read. It books
	// nothing and can only be removed; Template holds what could still be read.
	Unreadable bool
}

// BelegSend records that a neighbor's Beleg was sent/handed over in a year.
type BelegSend struct {
	InvoiceID     *int64 // nil denotes legacy annual delivery history
	ID            int64
	BillingYearID int64
	NeighborID    int64
	SentAt        time.Time
	Channel       string
}

// BelegShare is a stored public link to one festgeschriebener Beleg. Only the
// token's hash lives in the DB; the raw token is shown once at creation. The
// stored row enables self-service: chosen validity and revocation at any time.
type BelegShare struct {
	InvoiceID     *int64 // immutable document bound to this capability
	ID            int64
	NeighborID    int64
	BillingYearID int64
	ExpiresAt     time.Time
	CreatedAt     time.Time
	CreatedBy     string
	LastUsedAt    *time.Time
}

// BelegFeedback is a read-only neighbor response tied to one frozen invoice
// hash. It never changes the invoice or any booking.
type BelegFeedback struct {
	ID            int64
	InvoiceID     int64
	NeighborID    int64
	BillingYearID int64
	ContentHash   string
	Status        string
	LinePosition  *int
	Message       string
	CreatedAt     time.Time
}

// PriceBase is a pricing basis (Bemessungsgrundlage). It is published roughly
// every few years and reused by several billing years. Year documents when the
// basis becomes valid ("gültig ab"). Locking freezes its values.
type PriceBase struct {
	ID      int64
	Year    int
	Name    string
	Locked  bool
	Created time.Time
	// BillingIncrementH rounds billed machine hours UP to this step (0 = off);
	// MinimumH is the least billed per catalog machine booking (0 = off).
	BillingIncrementH decimal.Decimal
	MinimumH          decimal.Decimal
}

// HasBillingRule reports whether the basis rounds or floors machine hours.
func (b PriceBase) HasBillingRule() bool {
	return b.BillingIncrementH.IsPositive() || b.MinimumH.IsPositive()
}

// BilledHours applies the basis' minimum and increment to machine hours: a job
// up to the minimum is billed at the minimum, a longer one rounds up to the
// increment. Without a rule the hours stay unchanged. A booking keeps only its
// billed hours, and every change bills them again, so the minimum itself must not
// be rounded up, even if it lies between two steps. One step is more than a
// smaller minimum, which then never applies.
func (b PriceBase) BilledHours(hours decimal.Decimal) decimal.Decimal {
	if b.MinimumH.IsPositive() && b.MinimumH.GreaterThanOrEqual(b.BillingIncrementH) && hours.LessThanOrEqual(b.MinimumH) {
		return b.MinimumH
	}
	if b.BillingIncrementH.IsPositive() {
		return hours.Div(b.BillingIncrementH).Ceil().Mul(b.BillingIncrementH)
	}
	return hours
}

// Billing year workflow statuses.
const (
	YearInProgress = "in_progress"
	YearCompleted  = "completed"
)

// BillingYear (Abrechnungsjahr) is the unit the user works in: a calendar year
// bound to one pricing basis, with its own participating neighbors.
type BillingYear struct {
	ID      int64
	Year    int
	BaseID  int64
	Label   string
	Status  string
	Created time.Time
	// Base is populated on demand for convenience (may be nil).
	Base *PriceBase
}

// Completed reports whether the billing year has been closed.
func (y BillingYear) Completed() bool { return y.Status == YearCompleted }

// LoadLevel is a Belastungsstufe: cost per PS per hour (leicht/mittel/schwer).
type LoadLevel struct {
	ID        int64
	BaseID    int64
	Name      string
	CostPerPS decimal.Decimal
	SortOrder int
}

// Tractor: hourly rate = PS * LoadLevel.CostPerPS.
type Tractor struct {
	ID        int64
	BaseID    int64
	Ident     string
	Name      string
	PS        decimal.Decimal
	Active    bool
	SortOrder int
}

// Label returns a human-readable identifier, e.g. "4095 (100 PS)".
func (t Tractor) Label() string {
	base := t.Ident
	if t.Name != "" {
		base = t.Ident + " " + t.Name
	}
	return base + " (" + t.PS.String() + " PS)"
}

// Machine: hourly rate = WorkingWidth * CostPerAB.
type Machine struct {
	ID           int64
	BaseID       int64
	Name         string
	WorkingWidth decimal.Decimal
	CostPerAB    decimal.Decimal
	Active       bool
	Category     string
	SortOrder    int
	// SelfCostPerH is what running this machine COSTS per hour (Ausbaukarte 83).
	// The rate above is what it earns; without this there is only turnover and
	// no Deckungsbeitrag. 0 = not configured, and the margin stays hidden.
	SelfCostPerH      decimal.Decimal
	AcquisitionCost   decimal.Decimal
	ResidualValue     decimal.Decimal
	UsefulYears       int
	AnnualHours       decimal.Decimal
	FuelCostPerH      decimal.Decimal
	AnnualMaintenance decimal.Decimal
	AnnualInsurance   decimal.Decimal
	AnnualOtherCost   decimal.Decimal
}

// HourlyRate returns the machine's contribution to a rig's hourly rate. HTML
// templates invoke this method reflectively; calculation code should use
// calc.MachineRate so all equipment pricing flows through the catalog model.
func (m Machine) HourlyRate() decimal.Decimal {
	return money.Amount(m.WorkingWidth, m.CostPerAB)
}

// CalculatedSelfCost returns the transparent proposal from the stored
// assumptions. It never changes SelfCostPerH; callers must apply it explicitly.
func (m Machine) CalculatedSelfCost() (decimal.Decimal, bool) {
	if m.UsefulYears <= 0 || !m.AnnualHours.IsPositive() {
		return decimal.Zero, false
	}
	depreciable := m.AcquisitionCost.Sub(m.ResidualValue)
	if depreciable.IsNegative() {
		depreciable = decimal.Zero
	}
	annual := depreciable.Div(decimal.NewFromInt(int64(m.UsefulYears))).
		Add(m.AnnualMaintenance).Add(m.AnnualInsurance).Add(m.AnnualOtherCost)
	return annual.Div(m.AnnualHours).Add(m.FuelCostPerH).Round(2), true
}

// Gespann is a named fixed combination of a tractor, a load level and machines.
type Gespann struct {
	ID          int64
	BaseID      int64
	Name        string
	TractorID   *int64
	LoadLevelID *int64
	MachineIDs  []int64
	SortOrder   int
}

// Neighbor (Nachbar) is billed for booked work per year.
type Neighbor struct {
	ID      int64
	Name    string
	Note    string
	Address string // optional, for the invoice recipient block
	TaxID   string // optional recipient UID/tax number (§ 11 on invoices > 10k)
	Email   string // optional, for sending the Beleg/Rechnung by e-mail
	// PaymentTermDays overrides the company payment term for this neighbor
	// (nil = company default) — individual terms between neighbors are common.
	PaymentTermDays *int
	// IBAN is the neighbor's account, used by the bank-import matcher as the
	// second key after the invoice reference. Optional.
	IBAN                string
	EInvoiceStreet      string
	EInvoiceZIP         string
	EInvoiceTown        string
	EInvoiceCountryCode string
	EInvoiceOrderID     string
	Archived            bool
	// Anonymized marks a neighbor whose live personal data was erased (DSGVO
	// Art. 17) while retained invoice snapshots stay intact. Such rows are also
	// archived and cannot be edited. Repeated erasure scrubs any legacy live text.
	Anonymized bool
	Created    time.Time
}

// Entry is a booked unit of work with snapshotted pricing for stable exports.
type Entry struct {
	InvoiceLocked bool `json:"-"` // derived from an active immutable source assignment
	ID            int64
	NeighborID    int64
	BillingYearID int64
	Date          time.Time
	TaskLabel     string
	GespannID     *int64
	TractorID     *int64
	LoadLevelID   *int64
	TractorLabel  string
	LoadLabel     string
	MachineLabels string
	Hours         decimal.Decimal
	HourlyRate    decimal.Decimal
	// FuelAdjustmentLabel and FuelAdjustmentPerH snapshot the effective
	// operating-cost addition used when a catalog equipment rate was booked.
	FuelAdjustmentLabel string
	FuelAdjustmentPerH  decimal.Decimal
	// PriceTermLabel, PriceTermPct and PriceTermPerH snapshot the neighbor's
	// standing price term (if any) applied to a catalog machine rate: HourlyRate
	// is already discounted, PriceTermPerH is what the term took off per hour.
	PriceTermLabel string
	PriceTermPct   decimal.Decimal
	PriceTermPerH  decimal.Decimal
	Cost           decimal.Decimal
	// Unit/Quantity/UnitPrice generalize billing beyond hours: cost = quantity ×
	// unit price. For hour bookings Unit is "h", Quantity == Hours and UnitPrice
	// == HourlyRate. Other units: "ha", "Ballen", "m3", "Fuhre", "t" (or custom).
	Unit       string
	Quantity   decimal.Decimal
	UnitPrice  decimal.Decimal
	Note       string
	Voided     bool
	VoidReason string
	// VoidedAt is zero while active, or when voided before this was stored. New
	// bookings leave it out of their request fingerprint (entryGroupCopies).
	VoidedAt time.Time `json:",omitzero"`
	Created  time.Time
	// IdempotencyKey is set only for offline-captured bookings replayed from the
	// client queue; a unique index makes a duplicate replay a no-op.
	IdempotencyKey string
	// RequestFingerprint identifies active unified-form inputs without storing
	// raw request data. Empty keeps historical retry semantics for old callers.
	RequestFingerprint string
	// PersonID attributes a Mannstunden booking to a helper (nil for machine
	// bookings and everything booked before the Personenstamm existed).
	PersonID *int64
	// PersonName preserves the booked name even without a master-data link.
	PersonName string
	// FieldID and FieldLabel name the neighbor's field the work was done on:
	// a listed field (FieldID) or free text, with the name frozen in FieldLabel.
	FieldID    *int64
	FieldLabel string
	// MeterStart and MeterEnd are the tractor's hour-meter readings for an own
	// booking (both or neither). Evidence only: Hours stays what is billed.
	MeterStart decimal.NullDecimal
	MeterEnd   decimal.NullDecimal
	// Signature is an on-site signature captured with a new booking; the store
	// writes it in the booking's transaction. Never loaded with the entry.
	Signature *EntrySignature `json:"-"`
	// LinkedEntryID connects a companion booking to the machine booking it was
	// created with (person booked alongside the Gespann): the Mannstunden entry
	// points at the machine entry. Nil for everything else. The link is
	// informational — storno/delete of one side never cascades to the other.
	LinkedEntryID *int64
}

// WebauthnCredential is a registered passkey (public key only).
type WebauthnCredential struct {
	ID           int64
	CredentialID []byte
	PublicKey    []byte
	AAGUID       []byte
	SignCount    uint32
	Transports   string
	Name         string
	// BackupEligible/BackupState are the WebAuthn BE/BS flags captured at
	// registration. BE is fixed for the credential's life and must be replayed
	// on login or go-webauthn rejects the assertion.
	BackupEligible bool
	BackupState    bool
	Created        time.Time
	LastUsed       *time.Time
}

// LedgerEntry is one manual account posting for a neighbor in a billing year.
// A positive amount is an extra receivable (they owe more); a negative amount is
// a payable (I owe them). It nets against the work bookings for the year.
type LedgerEntry struct {
	ID          int64
	Amount      decimal.Decimal
	Description string
	Date        time.Time // editable posting date (like a booking's date)
	Voided      bool
	VoidReason  string
	Created     time.Time
	// TransferID links the two sides of a carry-forward; non-empty means this
	// posting is one half of a cross-year transfer that reverses as a unit.
	TransferID string
	// Booking retains the editable pricing snapshot for a unified counterclaim.
	// Nil identifies historical manual postings and settlement transfers.
	Booking *LedgerBooking
}

// DisplayDescription returns the structured booking summary when available and
// falls back to the legacy description for manual postings and transfers.
func (e LedgerEntry) DisplayDescription() string {
	if e.Booking != nil {
		if summary := strings.TrimSpace(e.Booking.Summary()); summary != "" {
			return summary
		}
	}
	if description := strings.TrimSpace(e.Description); description != "" {
		return description
	}
	return "Verrechnung"
}

// Payment is a dated amount a neighbor paid toward a billing year. Payments are
// decoupled from year status (a completed year still accepts them) and there may
// be several per (year, neighbor) — partial payments settle the balance over time.
type Payment struct {
	ID            int64
	BillingYearID int64
	NeighborID    int64
	Amount        decimal.Decimal
	PaidOn        time.Time
	Note          string
	// Method is how the money arrived (Überweisung, bar, Verrechnung, "").
	Method string
	// InvoiceID links the payment to the frozen invoice it settles (nil for
	// payments recorded before an invoice existed, or from before 0044).
	InvoiceID     *int64
	InvoiceNumber string // joined for display; empty when unlinked
	// ImportBatchID identifies payments and counter-entries controlled by the
	// immutable bank-import journal. Reversal is true for the counter-entry, and
	// Reversed for the payment that it takes back.
	ImportBatchID      *int64
	Reversal, Reversed bool
	// Linked marks a payment that was recorded by hand and later linked to a
	// credit of that import. Its note was typed, not imported.
	Linked  bool
	Created time.Time
}

// SharedNote is the note as it goes to the neighbor, in the Beleg or a data
// export. A payment that was taken back had been booked on the wrong account, so
// its note is what somebody else wrote to the bank.
func (p Payment) SharedNote() string {
	if p.Reversed {
		return ""
	}
	return p.Note
}

// DisplayAmount returns a positive amount for sign-aware payment templates.
func (p Payment) DisplayAmount() decimal.Decimal { return p.Amount.Abs() }

// PaymentPlan is one agreed installment (Ratenplan). Planned rows only — actual
// money flows through payments; the UI derives the state per installment by
// comparing the paid sum against the cumulative plan.
type PaymentPlan struct {
	ID            int64
	BillingYearID int64
	NeighborID    int64
	DueOn         time.Time
	Amount        decimal.Decimal
	Note          string
	Created       time.Time
}

// BackupSettings is the GUI-editable backup schedule: independent volume and S3
// cron expressions and retention counts. An empty cron disables that destination.
type BackupSettings struct {
	VolumeCron string
	VolumeKeep int
	S3Cron     string
	S3Keep     int
}

// InvoiceParty is a frozen issuer/recipient block on an invoice snapshot.
type InvoiceParty struct {
	Name        string `json:"name"`
	Address     string `json:"address"`
	TaxID       string `json:"tax_id"`         // issuer UID / recipient UID or tax number
	IBAN        string `json:"iban,omitempty"` // issuer bank account, frozen for payment (recipient: unset)
	Street      string `json:"street,omitempty"`
	ZIP         string `json:"zip,omitempty"`
	Town        string `json:"town,omitempty"`
	CountryCode string `json:"country_code,omitempty"`
	OrderID     string `json:"order_id,omitempty"`
}

// InvoiceLine is one frozen line item of an invoice snapshot.
type InvoiceLine struct {
	Date      time.Time       `json:"date"`
	Label     string          `json:"label"`
	Unit      string          `json:"unit"`
	Quantity  decimal.Decimal `json:"qty"`
	UnitPrice decimal.Decimal `json:"unit_price"`
	Cost      decimal.Decimal `json:"cost"`
}

// InvoiceContent is the immutable substance of an invoice, frozen at issuance
// (Festschreibung) so the document never changes even as bookings/prices do.
// The settlement side (ledger, payments, remaining) is deliberately NOT part of
// it — that stays live because it evolves after the invoice is handed over.
type InvoiceContent struct {
	Net             decimal.Decimal `json:"net"`
	VATRate         decimal.Decimal `json:"vat_rate"`
	VATAmount       decimal.Decimal `json:"vat_amount"`
	Gross           decimal.Decimal `json:"gross"`
	ShowVAT         bool            `json:"show_vat"`
	TaxMode         string          `json:"tax_mode"`
	TaxNote         string          `json:"tax_note"`
	ServiceFrom     time.Time       `json:"service_from"`
	ServiceTo       time.Time       `json:"service_to"`
	Issuer          InvoiceParty    `json:"issuer"`
	Recipient       InvoiceParty    `json:"recipient"`
	Lines           []InvoiceLine   `json:"lines"`
	PaymentTermDays int             `json:"payment_term_days,omitempty"`
	// PaymentTermFrozen distinguishes an explicitly frozen zero-day term from
	// legacy snapshots whose term was never stored. It is not invoice substance.
	PaymentTermFrozen bool `json:"-"`
	// Skonto terms FROZEN at issuance (zero = no clause): the discount is part of
	// the invoice's payment terms, so it must appear identically on the Beleg,
	// the PDF and the share link, and must never change after Festschreibung.
	// Rendering it live from the company row did neither — the PDF omitted it
	// and the on-screen clause vanished once time.Now() passed the deadline.
	// Snapshots from before this field simply carry no clause.
	SkontoPct   decimal.Decimal `json:"skonto_pct,omitempty"`
	SkontoUntil time.Time       `json:"skonto_until,omitempty"`
	Hash        string          `json:"-"` // sha256 over the canonical content
}

// invoiceUIDThreshold is the gross amount (§ 11 Abs. 1 Z 6 UStG) above which the
// recipient's UID is a mandatory invoice field.
var invoiceUIDThreshold = decimal.NewFromInt(10000)

// DunningStageTitle is the German document heading for a dunning stage — the
// single source for the letter, the PDF, the audit lines and the history list
// (the template func stageName), so a renamed stage cannot drift apart.
func DunningStageTitle(stage int) string {
	switch stage {
	case 1:
		return "1. Mahnung"
	case 2:
		return "2. Mahnung"
	default:
		return "Zahlungserinnerung"
	}
}

// MandatoryCheck is one § 11 UStG line item for the pre-issuance checklist.
type MandatoryCheck struct {
	Label  string // what is required
	Detail string // the current value (or empty when missing)
	OK     bool   // satisfied
}

// MandatoryChecks returns the § 11 UStG requirements as a checklist (both passed
// and failed), the single source the block-on-issue and the confirmation UI share.
// It is tax-mode aware: the VAT line applies only to pauschal/regel, the UID line
// only above the €10.000 threshold.
func (c InvoiceContent) MandatoryChecks() []MandatoryCheck {
	firstLine := func(s string) string {
		s = strings.TrimSpace(s)
		if i := strings.IndexByte(s, '\n'); i >= 0 {
			return strings.TrimSpace(s[:i])
		}
		return s
	}
	period := ""
	if !c.ServiceFrom.IsZero() {
		period = c.ServiceFrom.Format("02.01.2006")
		if !c.ServiceTo.IsZero() && !c.ServiceTo.Equal(c.ServiceFrom) {
			period += "–" + c.ServiceTo.Format("02.01.2006")
		}
	}
	checks := []MandatoryCheck{
		{"Absender-Name", firstLine(c.Issuer.Name), strings.TrimSpace(c.Issuer.Name) != ""},
		{"Absender-Adresse", firstLine(c.Issuer.Address), strings.TrimSpace(c.Issuer.Address) != ""},
		{"Empfänger-Name", firstLine(c.Recipient.Name), strings.TrimSpace(c.Recipient.Name) != ""},
		{"Empfänger-Adresse", firstLine(c.Recipient.Address), strings.TrimSpace(c.Recipient.Address) != ""},
		{"Leistungszeitraum", period, len(c.Lines) > 0 && period != ""},
	}
	if c.TaxMode == "pauschal" || c.TaxMode == "regel" {
		// Keep the configured precision (e.g. 13,5 %), don't round to whole percent.
		checks = append(checks, MandatoryCheck{"USt-Ausweis", c.VATRate.String() + " %", c.ShowVAT})
	}
	if c.Gross.GreaterThan(invoiceUIDThreshold) {
		checks = append(checks, MandatoryCheck{"Empfänger-UID (> 10.000 €)", firstLine(c.Recipient.TaxID), strings.TrimSpace(c.Recipient.TaxID) != ""})
	}
	return checks
}

// MissingMandatory returns the labels of the § 11 requirements not yet satisfied.
// An empty slice means the content may be issued as a formal Rechnung.
func (c InvoiceContent) MissingMandatory() []string {
	var m []string
	for _, ch := range c.MandatoryChecks() {
		if !ch.OK {
			m = append(m, ch.Label)
		}
	}
	return m
}

// Invoice is a Beleg issued as a formal Rechnung. Since Festschreibung it also
// carries the frozen content snapshot and the document kind/status so an invoice
// can be stornoed and a Gutschrift issued (a document history per neighbor+year).
type Invoice struct {
	ID            int64
	BillingYearID int64
	NeighborID    int64
	Number        string
	IssuedOn      time.Time
	Created       time.Time

	Kind                string // invoice | storno | gutschrift
	Status              string // issued | canceled
	ReferencesInvoiceID *int64 // storno/gutschrift → the original invoice
	PaymentReference    string
	Content             *InvoiceContent // nil for legacy rows not yet backfilled
}

// AuditEntry is one recorded action in the audit trail.
type AuditEntry struct {
	ID       int64
	UserID   *int64
	Username string
	Action   string
	Entity   string
	EntityID string
	Detail   string
	IP       string
	Created  time.Time
}

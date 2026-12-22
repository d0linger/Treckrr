package server

import (
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/d0linger/treckrr/internal/store"
)

// TestBankImportNote covers blank, boundary, and multibyte remittance references.
func TestBankImportNote(t *testing.T) {
	const prefix = "Bank-Import: "
	tests := []struct {
		name      string
		reference string
		want      string
		wantRunes int
	}{
		{
			name:      "empty reference",
			reference: "  ",
			want:      "Bank-Import",
			wantRunes: utf8.RuneCountInString("Bank-Import"),
		},
		{
			name:      "reference at limit",
			reference: strings.Repeat("a", maxNoteLen-utf8.RuneCountInString(prefix)),
			wantRunes: maxNoteLen,
		},
		{
			name:      "multibyte reference over limit",
			reference: strings.Repeat("ä", maxNoteLen+100),
			wantRunes: maxNoteLen,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := bankImportNote(tt.reference)
			if tt.want != "" && got != tt.want {
				t.Errorf("bankImportNote(%q) = %q, want %q", tt.reference, got, tt.want)
			}
			if gotRunes := utf8.RuneCountInString(got); gotRunes != tt.wantRunes {
				t.Errorf("bankImportNote() length = %d runes, want %d", gotRunes, tt.wantRunes)
			}
			if !utf8.ValidString(got) {
				t.Errorf("bankImportNote() returned invalid UTF-8: %q", got)
			}
			if strings.TrimSpace(tt.reference) != "" && !strings.HasPrefix(got, prefix) {
				t.Errorf("bankImportNote() = %q, want prefix %q", got, prefix)
			}
		})
	}
}

// TestNamedInvoices covers texts that name none, one or several invoices, and
// when those belong to one account.
func TestNamedInvoices(t *testing.T) {
	patterns := refPatterns([]store.InvoiceRefTarget{
		{ID: 1, YearID: 1, NeighborID: 1, PaymentReference: "2026-1"},
		{ID: 2, YearID: 1, NeighborID: 1, PaymentReference: "2026-2"},
		{ID: 3, YearID: 1, NeighborID: 2, PaymentReference: " 2026-3 "},
		{ID: 4, YearID: 1, NeighborID: 3, PaymentReference: "2026-1-B"},
		{ID: 5, YearID: 1, NeighborID: 1, PaymentReference: "17"},
		{ID: 6, YearID: 2, NeighborID: 1, PaymentReference: "17"},
		{ID: 7, YearID: 1, NeighborID: 4, PaymentReference: "  "},
	})
	for text, want := range map[string][]int64{ // two or more are several accounts unless noted
		"":                         nil,
		"Danke 12026-1":            nil,
		"Rechnung 2026-3":          {3},
		"2026-1 2026-1":            {1},
		"2026-1 und 2026-2":        {1, 2}, // one account
		"2026-2, 2026-1, 2026-3":   {1, 2, 3},
		"Rechnung 2026-1-B":        {4},
		"2026-1-B 2026-1-B":        {4},
		"2026-1-B, 2026-1":         {4, 1},
		"Rechnung 2026-3 / 2026-1": {1, 3},
		"Nr. 17":                   {5, 6}, // the same number in two years
	} {
		var got []int64
		named := namedInvoices(patterns, text)
		for _, invoice := range named {
			got = append(got, invoice.ID)
		}
		if !slices.Equal(got, want) {
			t.Errorf("%q names invoices %v, want %v", text, got, want)
		}
		if several := len(want) > 1 && text != "2026-1 und 2026-2"; severalAccounts(named) != several {
			t.Errorf("%q names several accounts = %v, want %v", text, !several, several)
		}
	}
}

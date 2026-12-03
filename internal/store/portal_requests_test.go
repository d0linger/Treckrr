package store

import (
	"testing"
	"time"
)

// A question asked after a proposal withdraws the proposal: the earlier
// appointment must not be shown as the current answer next to the question.
func TestPortalRequestAppointment(t *testing.T) {
	when := time.Date(2027, 3, 10, 8, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		status string
		shown  bool
	}{
		{PortalOpen, true}, // after "another day, please": the context of that reply
		{PortalProposed, true},
		{PortalAgreed, true},
		{PortalQuestion, false},
		{PortalDone, true},
		{PortalDeclined, true},
	} {
		t.Run(tc.status, func(t *testing.T) {
			got := PortalRequest{Status: tc.status, ProposedAt: &when}.Appointment()
			if (got != nil) != tc.shown {
				t.Errorf("Appointment() shown = %v, want %v", got != nil, tc.shown)
			}
			if none := (PortalRequest{Status: tc.status}).Appointment(); none != nil {
				t.Errorf("Appointment() without a proposal = %v, want nil", none)
			}
		})
	}
}

// A contact request can be closed with only one of its two proposed fields
// taken over; the pages name that per field.
func TestPortalRequestApplied(t *testing.T) {
	cases := []struct {
		name    string
		req     PortalRequest
		email   bool
		address bool
		partly  bool
	}{
		{"both applied", PortalRequest{Kind: PortalKindContact, Status: PortalDone, NewEmail: "a@example.invalid", NewAddress: "Weg 1", AppliedFields: "email,address"}, true, true, false},
		{"address only", PortalRequest{Kind: PortalKindContact, Status: PortalDone, NewEmail: "a@example.invalid", NewAddress: "Weg 1", AppliedFields: "address"}, false, true, true},
		{"email only", PortalRequest{Kind: PortalKindContact, Status: PortalDone, NewEmail: "a@example.invalid", NewAddress: "Weg 1", AppliedFields: "email"}, true, false, true},
		{"only field proposed", PortalRequest{Kind: PortalKindContact, Status: PortalDone, NewAddress: "Weg 1", AppliedFields: "address"}, false, true, false},
		{"still open", PortalRequest{Kind: PortalKindContact, Status: PortalOpen, NewEmail: "a@example.invalid", NewAddress: "Weg 1"}, false, false, false},
		{"declined", PortalRequest{Kind: PortalKindContact, Status: PortalDeclined, NewEmail: "a@example.invalid"}, false, false, false},
		{"job", PortalRequest{Kind: PortalKindJob, Status: PortalDone}, false, false, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.req.Applied("email"); got != tc.email {
				t.Errorf("Applied(email) = %v, want %v", got, tc.email)
			}
			if got := tc.req.Applied("address"); got != tc.address {
				t.Errorf("Applied(address) = %v, want %v", got, tc.address)
			}
			if got := tc.req.PartlyApplied(); got != tc.partly {
				t.Errorf("PartlyApplied() = %v, want %v", got, tc.partly)
			}
		})
	}
}

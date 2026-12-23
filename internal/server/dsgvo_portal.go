package server

import (
	"context"
	"time"

	"github.com/shopspring/decimal"
)

// dsgvoPortal is what the neighbor portal stores about a person: the links
// (never tokens or their hashes), the access log and everything the neighbor
// sent through it, with the operator's answers.
type dsgvoPortal struct {
	Links    []dsgvoPortalLink    `json:"links,omitempty"`
	Events   []dsgvoPortalEvent   `json:"events,omitempty"`
	Requests []dsgvoPortalRequest `json:"requests,omitempty"`
}

type dsgvoPortalLink struct {
	CreatedAt    time.Time  `json:"created_at"`
	ExpiresAt    time.Time  `json:"expires_at"`
	CreatedBy    string     `json:"created_by,omitempty"`
	LastUsedAt   *time.Time `json:"last_used_at,omitempty"`
	AllowJobs    bool       `json:"allow_jobs"`
	AllowContact bool       `json:"allow_contact"`
	AllowUsage   bool       `json:"allow_usage"`
}

type dsgvoPortalEvent struct {
	At    time.Time `json:"at"`
	Event string    `json:"event"`
}

type dsgvoPortalRequest struct {
	ID            int64            `json:"id"`
	CreatedAt     time.Time        `json:"created_at"`
	UpdatedAt     time.Time        `json:"updated_at"`
	Kind          string           `json:"kind"`
	Status        string           `json:"status"`
	Item          string           `json:"item,omitempty"`
	Rate          *decimal.Decimal `json:"rate,omitempty"`
	DateFrom      *time.Time       `json:"date_from,omitempty"`
	DateTo        *time.Time       `json:"date_to,omitempty"`
	Field         string           `json:"field,omitempty"`
	Hours         *decimal.Decimal `json:"hours,omitempty"`
	MeterStart    *decimal.Decimal `json:"meter_start,omitempty"`
	MeterEnd      *decimal.Decimal `json:"meter_end,omitempty"`
	NewEmail      string           `json:"new_email,omitempty"`
	NewAddress    string           `json:"new_address,omitempty"`
	Note          string           `json:"note,omitempty"`
	OperatorNote  string           `json:"operator_note,omitempty"`
	NeighborReply string           `json:"neighbor_reply,omitempty"`
	ProposedAt    *time.Time       `json:"proposed_at,omitempty"`
	AppliedFields string           `json:"applied_fields,omitempty"`
	EntryID       *int64           `json:"entry_id,omitempty"`
	DecidedBy     string           `json:"decided_by,omitempty"`
	DecidedAt     *time.Time       `json:"decided_at,omitempty"`
}

func nullDecimalPtr(d decimal.NullDecimal) *decimal.Decimal {
	if !d.Valid {
		return nil
	}
	return &d.Decimal
}

// dsgvoPortalExport collects the portal data of one neighbor; nil when the
// portal was never used for them.
func (s *Server) dsgvoPortalExport(ctx context.Context, neighborID int64) (*dsgvoPortal, error) {
	links, err := s.store.ListAllPortalShares(ctx, neighborID)
	if err != nil {
		return nil, err
	}
	events, err := s.store.ListPortalEvents(ctx, neighborID, 0)
	if err != nil {
		return nil, err
	}
	requests, err := s.store.ListNeighborPortalRequests(ctx, neighborID, 0)
	if err != nil {
		return nil, err
	}
	if len(links) == 0 && len(events) == 0 && len(requests) == 0 {
		return nil, nil
	}
	out := &dsgvoPortal{}
	for _, l := range links {
		out.Links = append(out.Links, dsgvoPortalLink{
			CreatedAt: l.CreatedAt, ExpiresAt: l.ExpiresAt, CreatedBy: exportActor(l.CreatedBy), LastUsedAt: l.LastUsedAt,
			AllowJobs: l.Jobs, AllowContact: l.Contact, AllowUsage: l.Usage,
		})
	}
	for _, e := range events {
		out.Events = append(out.Events, dsgvoPortalEvent{At: e.CreatedAt, Event: e.Event})
	}
	for _, r := range requests {
		out.Requests = append(out.Requests, dsgvoPortalRequest{
			ID: r.ID, CreatedAt: r.CreatedAt, UpdatedAt: r.UpdatedAt, Kind: r.Kind, Status: r.Status,
			Item: r.ItemLabel, Rate: nullDecimalPtr(r.Rate), DateFrom: r.DateFrom, DateTo: r.DateTo,
			Field: r.FieldLabel, Hours: nullDecimalPtr(r.Hours),
			MeterStart: nullDecimalPtr(r.MeterStart), MeterEnd: nullDecimalPtr(r.MeterEnd),
			NewEmail: r.NewEmail, NewAddress: r.NewAddress, Note: r.Note,
			OperatorNote: r.OperatorNote, NeighborReply: r.NeighborReply, ProposedAt: r.ProposedAt,
			AppliedFields: r.AppliedFields, EntryID: r.EntryID, DecidedBy: exportActor(r.DecidedBy), DecidedAt: r.DecidedAt,
		})
	}
	return out, nil
}

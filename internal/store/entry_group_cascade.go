package store

import (
	"context"
	"database/sql"

	"github.com/d0linger/treckrr/internal/models"
)

// VoidCascade returns the linked members that follow when clicked is voided or
// restored together with its booking. The confirm dialog and the write use this
// one rule, so the operator sees exactly what changes.
//
// Voiding takes every member that is still active; members voided earlier keep
// their own reason. Restoring takes only members voided for the same reason as
// clicked. Two empty reasons prove nothing (a group voided together always has
// one), and a member that an edit removed never comes back this way: reviving
// it would charge the neighbor for someone who did not work.
func VoidCascade(clicked models.Entry, members []models.Entry, voided bool) []models.Entry {
	var out []models.Entry
	for _, e := range members {
		if e.ID == clicked.ID || e.Voided == voided {
			continue
		}
		if !voided && (e.VoidReason != clicked.VoidReason || e.VoidReason == "" || e.VoidReason == RemovedFromGroupReason) {
			continue
		}
		out = append(out, e)
	}
	return out
}

// lockEntryGroupMembers locks the booking that id belongs to, from the primary
// row or any helper, and returns id's own row and all members in ascending ID
// order, the lock order of recurrence and deletion.
func lockEntryGroupMembers(ctx context.Context, tx *sql.Tx, id, yearID, neighborID int64) (models.Entry, []models.Entry, error) {
	rows, err := tx.QueryContext(ctx, entrySelect+`
		WHERE billing_year_id=$2 AND neighbor_id=$3
		  AND (SELECT COALESCE(self.linked_entry_id, self.id) FROM entries self WHERE self.id=$1)
		      IN (entries.id, entries.linked_entry_id)
		ORDER BY id FOR UPDATE`, id, yearID, neighborID)
	if err != nil {
		return models.Entry{}, nil, err
	}
	defer rows.Close()
	members, err := collectEntries(rows)
	if err != nil {
		return models.Entry{}, nil, err
	}
	for _, e := range members {
		if e.ID == id {
			return e, members, nil
		}
	}
	return models.Entry{}, nil, ErrNotFound
}

// beginEntryGroup opens a transaction that holds the booking's account and all
// of its members. The caller commits it or rolls it back.
func (s *Store) beginEntryGroup(ctx context.Context, id int64) (tx *sql.Tx, clicked models.Entry, members []models.Entry, err error) {
	yearID, neighborID, err := s.entryAccount(ctx, id)
	if err != nil {
		return nil, clicked, nil, err
	}
	tx, err = s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, clicked, nil, err
	}
	if err = lockMutableBookingAccount(ctx, tx, yearID, neighborID); err == nil {
		clicked, members, err = lockEntryGroupMembers(ctx, tx, id, yearID, neighborID)
	}
	if err != nil {
		_ = tx.Rollback()
		return nil, clicked, nil, err
	}
	return tx, clicked, members, nil
}

// SetEntryGroupVoided voids or restores a booking together with its linked
// members (see VoidCascade) in one transaction and returns the members that
// changed along with it. One invoiced member refuses the whole change. A repeat
// of a change already made does nothing, so it cannot reach other members.
func (s *Store) SetEntryGroupVoided(ctx context.Context, id int64, voided bool, reason string) ([]models.Entry, error) {
	tx, clicked, members, err := s.beginEntryGroup(ctx, id)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	if clicked.Voided == voided {
		return nil, tx.Commit()
	}
	linked := VoidCascade(clicked, members, voided)
	if voided && reason == "" && len(linked) > 0 {
		reason = voidedTogetherReason
	}
	for _, e := range append([]models.Entry{clicked}, linked...) {
		if e.InvoiceLocked {
			return nil, ErrInvoiceLocked
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE entries SET voided=$1, void_reason=$2 WHERE id=$3`, voided, reason, e.ID); err != nil {
			return nil, err
		}
	}
	return linked, tx.Commit()
}

// DeleteEntryGroup removes a booking and every linked member in one transaction
// and returns the members deleted along with it. Deleting only part would
// misreport the work as unmanned or as hours without a machine. The link is ON
// DELETE SET NULL, so the order of the deletes does not matter.
func (s *Store) DeleteEntryGroup(ctx context.Context, id int64) ([]models.Entry, error) {
	tx, _, members, err := s.beginEntryGroup(ctx, id)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	for _, e := range members {
		if err := lockEntryDeletion(ctx, tx, e.ID); err != nil {
			return nil, err
		}
	}
	linked := make([]models.Entry, 0, len(members))
	for _, e := range members {
		if _, err := tx.ExecContext(ctx, `DELETE FROM entries WHERE id=$1`, e.ID); err != nil {
			return nil, err
		}
		if e.ID != id {
			linked = append(linked, e)
		}
	}
	return linked, tx.Commit()
}

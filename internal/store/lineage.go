package store

import (
	"context"
	"fmt"
)

// lineageOf is the item that an item was first copied from, or itself. Every way
// to copy a price basis writes it as the copy's lineage_id.
const lineageOf = `COALESCE(src.lineage_id, src.id)`

// The item of every price basis (o) that stands for one item (i): its copy or
// original, else the item of the name that the printed label shows.
const (
	sameLineage         = `COALESCE(o.lineage_id, o.id) = COALESCE(i.lineage_id, i.id)`
	tractorCounterparts = `SELECT DISTINCT ON (o.base_id) o.base_id, o.id
		  FROM tractors i JOIN tractors o ON ` + sameLineage + ` OR o.ident = i.ident
		 WHERE i.id = $1 ORDER BY o.base_id, ` + sameLineage + ` DESC`
	machineCounterparts = `SELECT DISTINCT ON (o.base_id) o.base_id, o.id
		  FROM machines i JOIN machines o ON ` + sameLineage + ` OR o.name = i.name
		 WHERE i.id = $1 ORDER BY o.base_id, ` + sameLineage + ` DESC`
	rigCounterparts = `SELECT DISTINCT ON (o.base_id) o.base_id, o.id
		  FROM gespanne i JOIN gespanne o ON ` + sameLineage + ` OR o.name = i.name
		 WHERE i.id = $1 ORDER BY o.base_id, ` + sameLineage + ` DESC`
)

// Counterparts returns, by price basis, the item that corresponds to a tractor,
// machine or gespann of any basis, the item itself included. A basis without
// such an item is missing.
func (s *Store) Counterparts(ctx context.Context, kind string, id int64) (map[int64]int64, error) {
	var query string
	switch kind {
	case "tractor":
		query = tractorCounterparts
	case "machine":
		query = machineCounterparts
	case "gespann":
		query = rigCounterparts
	default:
		return nil, fmt.Errorf("unknown kind of equipment %q", kind)
	}
	rows, err := s.db.QueryContext(ctx, query, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := make(map[int64]int64)
	for rows.Next() {
		var baseID, itemID int64
		if err := rows.Scan(&baseID, &itemID); err != nil {
			return nil, err
		}
		items[baseID] = itemID
	}
	return items, rows.Err()
}

package store

import (
	"context"
	"fmt"
)

// lineageOf is the item that an item was first copied from, or itself. Every way
// to copy a price basis writes it as the copy's lineage_id.
const lineageOf = `COALESCE(src.lineage_id, src.id)`

// The item of every price basis (o) that stands for one item (i): its copy or
// original, else the item of the name that the printed label shows. The name of
// the item that o was first copied from (src) counts as well, and more than its
// own: i may be older than the recorded origins, and o renamed since. It does not
// count if the basis of i has another copy of that item, because then i is a new
// one that took over the name.
const (
	sameLineage         = `COALESCE(o.lineage_id, o.id) = COALESCE(i.lineage_id, i.id)`
	tractorCounterparts = `SELECT DISTINCT ON (o.base_id) o.base_id, o.id
		  FROM tractors i CROSS JOIN tractors o LEFT JOIN tractors src ON src.id = o.lineage_id
		   AND NOT EXISTS (SELECT 1 FROM tractors c WHERE c.base_id = i.base_id AND COALESCE(c.lineage_id, c.id) = src.id)
		 WHERE i.id = $1 AND (` + sameLineage + ` OR src.ident = i.ident OR o.ident = i.ident)
		 ORDER BY o.base_id, ` + sameLineage + ` DESC, COALESCE(src.ident = i.ident, false) DESC, o.lineage_id`
	machineCounterparts = `SELECT DISTINCT ON (o.base_id) o.base_id, o.id
		  FROM machines i CROSS JOIN machines o LEFT JOIN machines src ON src.id = o.lineage_id
		   AND NOT EXISTS (SELECT 1 FROM machines c WHERE c.base_id = i.base_id AND COALESCE(c.lineage_id, c.id) = src.id)
		 WHERE i.id = $1 AND (` + sameLineage + ` OR src.name = i.name OR o.name = i.name)
		 ORDER BY o.base_id, ` + sameLineage + ` DESC, COALESCE(src.name = i.name, false) DESC, o.lineage_id`
	rigCounterparts = `SELECT DISTINCT ON (o.base_id) o.base_id, o.id
		  FROM gespanne i CROSS JOIN gespanne o LEFT JOIN gespanne src ON src.id = o.lineage_id
		   AND NOT EXISTS (SELECT 1 FROM gespanne c WHERE c.base_id = i.base_id AND COALESCE(c.lineage_id, c.id) = src.id)
		 WHERE i.id = $1 AND (` + sameLineage + ` OR src.name = i.name OR o.name = i.name)
		 ORDER BY o.base_id, ` + sameLineage + ` DESC, COALESCE(src.name = i.name, false) DESC, o.lineage_id`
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

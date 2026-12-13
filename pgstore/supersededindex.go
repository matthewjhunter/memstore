package pgstore

import (
	"context"
	"fmt"
)

// migrateV13 indexes memstore_facts.superseded_by.
//
// Two things look a fact up by what superseded it. The history of a fact walks
// back along its chain asking, a step at a time, "which fact was superseded by
// this one?" (historyByID). And superseded_by is a foreign key onto the same
// table, so deleting any fact makes Postgres look for rows that point at it.
// With no index both were a scan of every fact: per version for the walk, per
// row for the delete.
//
// The index is partial because nearly every fact has never been superseded and
// a null can match neither lookup. The id follows superseded_by so the walk's
// "lowest id first" needs no sort.
//
// It is built without CONCURRENTLY: migrations run inside the store's startup,
// before it serves anything, and the build is a single pass over one narrow
// column pair.
func (s *PostgresStore) migrateV13(ctx context.Context) error {
	const q = `CREATE INDEX IF NOT EXISTS idx_memstore_superseded_by
	             ON memstore_facts (superseded_by, id)
	             WHERE superseded_by IS NOT NULL`
	if _, err := s.pool.Exec(ctx, q); err != nil {
		return fmt.Errorf("pgstore: migrateV13: %w", err)
	}
	return nil
}

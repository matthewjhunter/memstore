package pgstore_test

import (
	"context"
	"strings"
	"testing"
)

// The walk back along a supersession chain asks, at each step, which fact was
// superseded by this one. Without an index on superseded_by that is a scan of
// the whole table per version, and it is also what Postgres has to do to check
// the foreign key whenever a fact is deleted.
//
// The planner will not choose an index over a handful of test rows, so
// sequential scans are switched off for the EXPLAIN: the test is that the index
// can serve the lookup, which fails if it is missing or its predicate stops
// matching the query.
func TestSupersededByLookupHasAnIndex(t *testing.T) {
	pool := testPool(t)
	newTestStoreOn(t, pool, "test")
	ctx := context.Background()

	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("Begin: %v", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck // read-only transaction
	if _, err := tx.Exec(ctx, `SET LOCAL enable_seqscan = off`); err != nil {
		t.Fatalf("SET LOCAL: %v", err)
	}
	rows, err := tx.Query(ctx, `EXPLAIN SELECT id FROM memstore_facts WHERE superseded_by = 1 ORDER BY id LIMIT 1`)
	if err != nil {
		t.Fatalf("EXPLAIN: %v", err)
	}
	var plan strings.Builder
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			t.Fatalf("scanning plan: %v", err)
		}
		plan.WriteString(line + "\n")
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("reading plan: %v", err)
	}
	if !strings.Contains(plan.String(), "idx_memstore_superseded_by") {
		t.Errorf("predecessor lookup does not use idx_memstore_superseded_by:\n%s", plan.String())
	}
}

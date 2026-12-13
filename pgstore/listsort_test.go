package pgstore

import (
	"slices"
	"testing"

	"github.com/matthewjhunter/memstore"
)

// The root package advertises the sort keys and this package maps them to
// columns. A key added to one list and not the other is either refused by the
// store after the API accepted it, or sortable here without being advertised.
func TestListSortColumnsCoverEveryKey(t *testing.T) {
	keys := memstore.ListSortKeys()
	for _, k := range keys {
		if _, ok := listSortColumns[k]; !ok {
			t.Errorf("sort key %q is advertised but has no column", k)
		}
	}
	for k := range listSortColumns {
		if !slices.Contains(keys, k) {
			t.Errorf("column mapping for %q is not an advertised sort key", k)
		}
	}
}

func TestListOrderBy(t *testing.T) {
	for _, tc := range []struct {
		key  string
		desc bool
		want string
	}{
		{"", false, " ORDER BY id ASC"},
		{"id", true, " ORDER BY id DESC"},
		{"created_at", true, " ORDER BY created_at DESC NULLS LAST, id DESC"},
		{"last_used_at", false, " ORDER BY last_used_at ASC NULLS LAST, id ASC"},
	} {
		got, err := listOrderBy(tc.key, tc.desc)
		if err != nil {
			t.Errorf("listOrderBy(%q, %v): %v", tc.key, tc.desc, err)
			continue
		}
		if got != tc.want {
			t.Errorf("listOrderBy(%q, %v) = %q, want %q", tc.key, tc.desc, got, tc.want)
		}
	}
	if _, err := listOrderBy("content", false); err == nil {
		t.Error("listOrderBy with an unknown key: want an error, got none")
	}
}

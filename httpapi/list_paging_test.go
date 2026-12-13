package httpapi_test

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/matthewjhunter/memstore"
)

// seedPagingFacts inserts five facts whose creation order is the reverse of
// their id order, one of them a task, and returns nothing: the tests read them
// back by content.
func seedPagingFacts(t *testing.T, store memstore.Store) {
	t.Helper()
	base := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	for i, f := range []struct{ content, kind string }{
		{"e", ""}, {"d", ""}, {"c", "task"}, {"b", ""}, {"a", ""},
	} {
		if _, err := store.Insert(context.Background(), memstore.Fact{
			Content: f.content, Subject: "paging", Category: "test", Kind: f.kind,
			CreatedAt: base.Add(-time.Duration(i) * time.Second),
		}); err != nil {
			t.Fatalf("inserting %q: %v", f.content, err)
		}
	}
}

func listContents(t *testing.T, resp *http.Response) string {
	t.Helper()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	var facts []memstore.Fact
	decodeJSON(t, resp, &facts)
	var b strings.Builder
	for _, f := range facts {
		b.WriteString(f.Content)
	}
	return b.String()
}

func TestList_SortOffsetAndExclude(t *testing.T) {
	h, store := newTestHandler(t)
	seedPagingFacts(t, store)

	for _, tc := range []struct {
		name, query        string
		want               string
		wantSort, wantMore string
	}{
		// With no new parameter the body is what it always was: every row,
		// oldest id first. The sort header is still sent, so a caller can tell
		// this daemon from one that would ignore the parameters.
		{"no parameters", "", "edcba", "id asc", ""},
		{"limit alone still means the first N by id", "limit=2", "ed", "id asc", ""},
		{"limit with offset, no page probe", "limit=2&offset=2", "cb", "id asc", ""},
		{"offset alone returns the rest", "offset=3", "ba", "id asc", ""},
		{"sort ascending is the default direction", "sort=created_at", "abcde", "created_at asc", ""},
		{"sort descending", "sort=created_at&dir=desc", "edcba", "created_at desc", ""},
		{"dir without sort reverses the default order", "dir=desc", "abcde", "id desc", ""},
		{"first page", "sort=created_at&dir=asc&size=2", "ab", "created_at asc", "true"},
		{"second page", "sort=created_at&dir=asc&size=2&offset=2", "cd", "created_at asc", "true"},
		{"last page, short", "sort=created_at&dir=asc&size=2&offset=4", "e", "created_at asc", "false"},
		// Five rows in pages of five: the page is full and nothing follows it.
		// Reading "full page" as "more to come" would send the caller for an
		// empty one.
		{"exactly full last page", "sort=created_at&size=5", "abcde", "created_at asc", "false"},
		{"offset past the end", "size=2&offset=40", "", "id asc", "false"},
		{"excluded kind does not shorten the page", "sort=created_at&size=3&exclude_kind=task", "abd", "created_at asc", "true"},
		{"several excluded kinds", "sort=created_at&exclude_kind=task&exclude_kind=absent", "abde", "created_at asc", ""},
		{"exclusion with existing filters", "subject=paging&category=test&exclude_kind=task&sort=id&dir=desc&size=10", "abde", "id desc", "false"},
		{"kind and sort", "kind=task&sort=created_at&dir=desc", "c", "created_at desc", ""},
		// Paging input is clamped rather than refused, as the shared paging
		// package does everywhere it is used.
		{"oversized page is capped", "size=100000", "edcba", "id asc", "false"},
		{"unreadable size falls back to the default", "size=lots", "edcba", "id asc", "false"},
		{"unreadable offset is the first page", "size=2&offset=two", "ed", "id asc", "true"},
		{"negative offset is the first page", "size=2&offset=-4", "ed", "id asc", "true"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp := doJSON(t, h, "GET", "/v1/facts?"+tc.query, nil)
			if got := listContents(t, resp); got != tc.want {
				t.Errorf("rows = %q, want %q", got, tc.want)
			}
			if got := resp.Header.Get(memstore.ListSortHeader); got != tc.wantSort {
				t.Errorf("%s = %q, want %q", memstore.ListSortHeader, got, tc.wantSort)
			}
			if got := resp.Header.Get(memstore.ListHasMoreHeader); got != tc.wantMore {
				t.Errorf("%s = %q, want %q", memstore.ListHasMoreHeader, got, tc.wantMore)
			}
		})
	}
}

// A sort this endpoint cannot honour is refused. Falling back to the default
// order would answer 200 with the wrong rows, which a caller cannot tell from
// success. So is asking for a page two ways at once.
func TestList_RejectsBadSort(t *testing.T) {
	h, store := newTestHandler(t)
	seedPagingFacts(t, store)

	for _, query := range []string{
		"sort=content",
		"sort=created_at%20desc",
		"sort=created_at&dir=down",
		"dir=DESC",
		"size=2&limit=2",
		"exclude_kind=",
	} {
		resp := doJSON(t, h, "GET", "/v1/facts?"+query, nil)
		if resp.StatusCode != http.StatusBadRequest {
			t.Errorf("GET /v1/facts?%s: status = %d, want 400", query, resp.StatusCode)
		}
		resp.Body.Close()
	}
}

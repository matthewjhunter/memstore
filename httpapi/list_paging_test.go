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
// their id order, one of them a task. The tests read them back by content.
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

func contentsOf(facts []memstore.Fact) string {
	var b strings.Builder
	for _, f := range facts {
		b.WriteString(f.Content)
	}
	return b.String()
}

// Without ?size= the response is the bare array it has always been, now in
// whatever order was asked for.
func TestList_SortOffsetAndExclude(t *testing.T) {
	h, store := newTestHandler(t)
	seedPagingFacts(t, store)

	for _, tc := range []struct {
		name, query string
		want        string
	}{
		{"no parameters", "", "edcba"},
		{"limit alone still means the first N by id", "limit=2", "ed"},
		{"limit with offset", "limit=2&offset=2", "cb"},
		{"offset alone returns the rest", "offset=3", "ba"},
		{"unreadable offset is clamped to the start", "offset=two", "edcba"},
		{"sort ascending is the default direction", "sort=created_at", "abcde"},
		{"sort descending", "sort=created_at&dir=desc", "edcba"},
		{"dir without sort reverses the default order", "dir=desc", "abcde"},
		{"several excluded kinds", "sort=created_at&exclude_kind=task&exclude_kind=absent", "abde"},
		{"exclusion with existing filters", "subject=paging&category=test&exclude_kind=task&sort=id&dir=desc&limit=10", "abde"},
		{"kind and sort", "kind=task&sort=created_at&dir=desc", "c"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp := doJSON(t, h, "GET", "/v1/facts?"+tc.query, nil)
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("status = %d, want 200", resp.StatusCode)
			}
			var facts []memstore.Fact
			decodeJSON(t, resp, &facts)
			if got := contentsOf(facts); got != tc.want {
				t.Errorf("rows = %q, want %q", got, tc.want)
			}
			if got := resp.Header.Get("Link"); got != "" {
				t.Errorf("Link = %q on an unpaged list, want none", got)
			}
		})
	}
}

// With ?size= the response is one page in the shared paging envelope, and the
// Link header carries the same prev/next signal.
func TestList_Paged(t *testing.T) {
	h, store := newTestHandler(t)
	seedPagingFacts(t, store)

	const base = "/v1/facts?"
	for _, tc := range []struct {
		name, query      string
		want             string
		offset, size     int
		hasPrev, hasNext bool
		link             string
	}{
		{"first page", "dir=asc&size=2&sort=created_at", "ab", 0, 2, false, true,
			`<` + base + `dir=asc&offset=2&size=2&sort=created_at>; rel="next"`},
		{"second page", "dir=asc&offset=2&size=2&sort=created_at", "cd", 2, 2, true, true,
			`<` + base + `dir=asc&size=2&sort=created_at>; rel="prev", <` + base + `dir=asc&offset=4&size=2&sort=created_at>; rel="next"`},
		{"last page, short", "offset=4&size=2&sort=created_at", "e", 4, 2, true, false,
			`<` + base + `offset=2&size=2&sort=created_at>; rel="prev"`},
		// Five rows in pages of five: the page is full and nothing follows it.
		// Reading "full page" as "more to come" would send the caller for an
		// empty one.
		{"exactly full only page", "size=5&sort=created_at", "abcde", 0, 5, false, false, ""},
		{"offset past the end", "offset=40&size=2", "", 40, 2, true, false,
			`<` + base + `offset=38&size=2>; rel="prev"`},
		{"excluded kind does not shorten the page", "exclude_kind=task&size=3&sort=created_at", "abd", 0, 3, false, true,
			`<` + base + `exclude_kind=task&offset=3&size=3&sort=created_at>; rel="next"`},
		// Paging input is clamped rather than refused, as the shared paging
		// package does wherever it is used. The envelope reports what was
		// applied.
		{"oversized page is capped", "size=100000", "edcba", 0, 200, false, false, ""},
		{"unreadable size falls back to the default", "size=lots", "edcba", 0, 50, false, false, ""},
		{"unreadable offset is the first page", "offset=two&size=2", "ed", 0, 2, false, true,
			`<` + base + `offset=2&size=2>; rel="next"`},
		{"negative offset is the first page", "offset=-4&size=2", "ed", 0, 2, false, true,
			`<` + base + `offset=2&size=2>; rel="next"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp := doJSON(t, h, "GET", base+tc.query, nil)
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("status = %d, want 200", resp.StatusCode)
			}
			// Decoded by field name, not through paging.Page, so that a
			// renamed key in the envelope fails here.
			var page struct {
				Items    *[]memstore.Fact `json:"items"`
				Offset   *int             `json:"offset"`
				PageSize *int             `json:"page_size"`
				HasPrev  *bool            `json:"has_prev"`
				HasNext  *bool            `json:"has_next"`
			}
			decodeJSON(t, resp, &page)
			if page.Items == nil || page.Offset == nil || page.PageSize == nil || page.HasPrev == nil || page.HasNext == nil {
				t.Fatalf("envelope is missing a field or has a null items: %+v", page)
			}
			if got := contentsOf(*page.Items); got != tc.want {
				t.Errorf("items = %q, want %q", got, tc.want)
			}
			if *page.Offset != tc.offset || *page.PageSize != tc.size {
				t.Errorf("offset, page_size = %d, %d; want %d, %d", *page.Offset, *page.PageSize, tc.offset, tc.size)
			}
			if *page.HasPrev != tc.hasPrev || *page.HasNext != tc.hasNext {
				t.Errorf("has_prev, has_next = %v, %v; want %v, %v", *page.HasPrev, *page.HasNext, tc.hasPrev, tc.hasNext)
			}
			if got := resp.Header.Get("Link"); got != tc.link {
				t.Errorf("Link = %q\n       want %q", got, tc.link)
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
		"sort=",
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

package httpapi_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"

	"github.com/matthewjhunter/memstore"
	"github.com/matthewjhunter/memstore/httpapi"
	"github.com/matthewjhunter/memstore/internal/teststore"
	"github.com/matthewjhunter/memstore/pgstore"
)

// listCase is one list endpoint with four rows behind it. label names a row
// from its JSON so the cases can be checked with one table.
type listCase struct {
	name  string
	path  string // may already carry a query
	label func(json.RawMessage) string
	want  []string // the four rows, in the endpoint's order
}

func join(path, query string) string {
	if strings.Contains(path, "?") {
		return path + "&" + query
	}
	return path + "?" + query
}

// Every list endpoint reads the same paging parameters and answers in the same
// two shapes. This runs the same checks against each, so an endpoint that is
// added without going through serveList, or that orders its rows differently
// from one call to the next, fails here.
func TestListEndpointsPageAlike(t *testing.T) {
	embedder := &mockEmbedder{dim: 4}
	ctx := context.Background()
	// The fact store and the session store share one private database.
	pool := teststore.Pool(t)
	store := teststore.NewOn(t, pool, embedder, "test")
	ss, err := pgstore.NewSessionStore(ctx, pool)
	if err != nil {
		t.Fatalf("NewSessionStore: %v", err)
	}
	h := httpapi.New(store, embedder, "", httpapi.WithSessionStore(ss))

	insert := func(content, subject, subsystem string) int64 {
		t.Helper()
		id, err := store.Insert(ctx, memstore.Fact{Content: content, Subject: subject, Category: "test", Subsystem: subsystem})
		if err != nil {
			t.Fatalf("inserting %q: %v", content, err)
		}
		return id
	}

	// A chain of four versions under one subject.
	var chain []int64
	for i := 1; i <= 4; i++ {
		chain = append(chain, insert(fmt.Sprintf("v%d", i), "chained", ""))
		if i > 1 {
			if err := store.Supersede(ctx, chain[i-2], chain[i-1]); err != nil {
				t.Fatalf("Supersede: %v", err)
			}
		}
	}
	// Four subsystems under another.
	for _, name := range []string{"delta", "alpha", "charlie", "bravo"} {
		insert("in "+name, "subsystemed", name)
	}
	// Four links out of one fact.
	hub := insert("hub", "linked", "")
	for i := 1; i <= 4; i++ {
		spoke := insert(fmt.Sprintf("spoke %d", i), "linked", "")
		if _, err := store.LinkFacts(ctx, hub, spoke, "ref", false, fmt.Sprintf("l%d", i), nil); err != nil {
			t.Fatalf("LinkFacts: %v", err)
		}
	}
	// Four pending hints, best first.
	for i, text := range []string{"h1", "h2", "h3", "h4"} {
		if _, err := ss.StoreHint(ctx, memstore.ContextHint{
			SessionID: "paged", CWD: "/proj/paged", HintText: text, Relevance: 1 - float64(i)/10, Desirability: 1,
		}); err != nil {
			t.Fatalf("StoreHint: %v", err)
		}
	}

	field := func(path ...string) func(json.RawMessage) string {
		return func(raw json.RawMessage) string {
			var v any
			if err := json.Unmarshal(raw, &v); err != nil {
				return "unreadable: " + err.Error()
			}
			for _, p := range path {
				m, ok := v.(map[string]any)
				if !ok {
					return fmt.Sprintf("no %q in %s", p, raw)
				}
				v = m[p]
			}
			return fmt.Sprint(v)
		}
	}
	bare := func(raw json.RawMessage) string {
		var s string
		if err := json.Unmarshal(raw, &s); err != nil {
			return "unreadable: " + err.Error()
		}
		return s
	}

	cases := []listCase{
		{"facts", "/v1/facts?subject=subsystemed&sort=id&dir=desc", field("Content"), []string{"in bravo", "in charlie", "in alpha", "in delta"}},
		{"chain history", fmt.Sprintf("/v1/facts/%d/history", chain[2]), field("Fact", "Content"), []string{"v1", "v2", "v3", "v4"}},
		{"subject history", "/v1/history/chained", field("Fact", "Content"), []string{"v1", "v2", "v3", "v4"}},
		{"subsystems", "/v1/subsystems?subject=subsystemed", bare, []string{"alpha", "bravo", "charlie", "delta"}},
		{"links", fmt.Sprintf("/v1/facts/%d/links?direction=outbound", hub), field("Label"), []string{"l1", "l2", "l3", "l4"}},
		{"hints", "/v1/context/hints?session_id=paged", field("hint_text"), []string{"h1", "h2", "h3", "h4"}},
	}

	labels := func(tc listCase, raws []json.RawMessage) string {
		var out []string
		for _, raw := range raws {
			out = append(out, tc.label(raw))
		}
		return strings.Join(out, " ")
	}
	array := func(t *testing.T, tc listCase, query string) string {
		t.Helper()
		target := tc.path
		if query != "" {
			target = join(tc.path, query)
		}
		resp := doJSON(t, h, "GET", target, nil)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET %s: status = %d, want 200", target, resp.StatusCode)
		}
		if got := resp.Header.Get("Link"); got != "" {
			t.Errorf("GET %s: Link = %q on an unpaged list, want none", target, got)
		}
		var raws []json.RawMessage
		decodeJSON(t, resp, &raws)
		return labels(tc, raws)
	}
	type envelope struct {
		Items    *[]json.RawMessage `json:"items"`
		Offset   *int               `json:"offset"`
		PageSize *int               `json:"page_size"`
		HasPrev  *bool              `json:"has_prev"`
		HasNext  *bool              `json:"has_next"`
	}
	paged := func(t *testing.T, tc listCase, query string) (string, envelope, string) {
		t.Helper()
		target := join(tc.path, query)
		resp := doJSON(t, h, "GET", target, nil)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET %s: status = %d, want 200", target, resp.StatusCode)
		}
		var env envelope
		decodeJSON(t, resp, &env)
		if env.Items == nil || env.Offset == nil || env.PageSize == nil || env.HasPrev == nil || env.HasNext == nil {
			t.Fatalf("GET %s: envelope is missing a field or has null items: %+v", target, env)
		}
		return labels(tc, *env.Items), env, resp.Header.Get("Link")
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			whole := strings.Join(tc.want, " ")

			// Unpaged: the bare array, as before, with limit and offset.
			if got := array(t, tc, ""); got != whole {
				t.Errorf("whole list = %q, want %q", got, whole)
			}
			if got, want := array(t, tc, "limit=2&offset=1"), strings.Join(tc.want[1:3], " "); got != want {
				t.Errorf("limit=2&offset=1 = %q, want %q", got, want)
			}
			if got, want := array(t, tc, "offset=3"), tc.want[3]; got != want {
				t.Errorf("offset=3 = %q, want %q", got, want)
			}

			// Paged: walk it two rows at a time by following has_next.
			var walked []string
			for offset := 0; ; offset += 2 {
				if offset > 8 {
					t.Fatal("paging did not terminate")
				}
				got, env, link := paged(t, tc, fmt.Sprintf("size=2&offset=%d", offset))
				walked = append(walked, got)
				if *env.Offset != offset || *env.PageSize != 2 {
					t.Errorf("offset %d: envelope says offset %d, page_size %d", offset, *env.Offset, *env.PageSize)
				}
				if *env.HasPrev != (offset > 0) {
					t.Errorf("offset %d: has_prev = %v", offset, *env.HasPrev)
				}
				// The header and the body agree.
				if strings.Contains(link, `rel="next"`) != *env.HasNext {
					t.Errorf("offset %d: has_next = %v but Link = %q", offset, *env.HasNext, link)
				}
				if strings.Contains(link, `rel="prev"`) != *env.HasPrev {
					t.Errorf("offset %d: has_prev = %v but Link = %q", offset, *env.HasPrev, link)
				}
				if !*env.HasNext {
					break
				}
			}
			if got := strings.Join(walked, " "); got != whole {
				t.Errorf("paged walk = %q, want %q", got, whole)
			}
			// Four rows in pages of two: the second page is full and is the last.
			if len(walked) != 2 {
				t.Errorf("walk took %d pages, want 2", len(walked))
			}

			// Past the end: an empty page, not an error and not null.
			got, env, _ := paged(t, tc, "size=2&offset=40")
			if got != "" || *env.HasNext || !*env.HasPrev {
				t.Errorf("past the end: items %q, has_next %v, has_prev %v", got, *env.HasNext, *env.HasPrev)
			}

			// A page asked for two ways is refused.
			resp := doJSON(t, h, "GET", join(tc.path, "size=2&limit=2"), nil)
			if resp.StatusCode != http.StatusBadRequest {
				t.Errorf("size with limit: status = %d, want 400", resp.StatusCode)
			}
			resp.Body.Close()
		})
	}
}

// A fact that does not exist is a 404 in either shape. An empty page must not
// stand in for it.
func TestChainHistoryOfMissingFactIs404WhenPaged(t *testing.T) {
	h, _ := newTestHandler(t)
	for _, query := range []string{"", "?size=2", "?size=2&offset=40", "?limit=2&offset=3"} {
		resp := doJSON(t, h, "GET", "/v1/facts/987654321/history"+query, nil)
		if resp.StatusCode != http.StatusNotFound {
			t.Errorf("GET history%s of a missing fact: status = %d, want 404", query, resp.StatusCode)
		}
		resp.Body.Close()
	}
}

// With no session store there are no hints: an empty list in whichever shape
// was asked for.
func TestHintsWithoutSessionStoreIsAnEmptyListInEitherShape(t *testing.T) {
	h, _ := newTestHandler(t)

	resp := doJSON(t, h, "GET", "/v1/context/hints?session_id=x", nil)
	var arr []json.RawMessage
	decodeJSON(t, resp, &arr)
	if arr == nil || len(arr) != 0 {
		t.Errorf("unpaged: got %v, want an empty array", arr)
	}

	resp = doJSON(t, h, "GET", "/v1/context/hints?session_id=x&size=5", nil)
	var env struct {
		Items   *[]json.RawMessage `json:"items"`
		HasNext bool               `json:"has_next"`
	}
	decodeJSON(t, resp, &env)
	if env.Items == nil || len(*env.Items) != 0 || env.HasNext {
		t.Errorf("paged: got %+v, want an empty page", env)
	}
}

// A client that follows rel="next" must land on the next page wherever the API
// is mounted. The handler cannot see the prefix it is served under, so a Link
// target that names a path names the wrong one; this walks the list by
// resolving each target against the URL that was requested, as RFC 8288 says a
// client does, through a real server mounted under the prefix.
func TestLinkHeaderIsFollowableUnderAMountPrefix(t *testing.T) {
	h, store := newTestHandler(t)
	seedPagingFacts(t, store)
	srv := httptest.NewServer(httpapi.Mount(httpapi.DefaultPrefix, h))
	defer srv.Close()

	next := regexp.MustCompile(`<([^>]*)>; rel="next"`)
	prev := regexp.MustCompile(`<([^>]*)>; rel="prev"`)

	current, err := url.Parse(srv.URL + httpapi.DefaultPrefix + "/v1/facts?sort=created_at&size=2")
	if err != nil {
		t.Fatal(err)
	}
	var walked string
	var lastLink string
	var lastURL *url.URL
	for page := 0; ; page++ {
		if page > 5 {
			t.Fatalf("following rel=next did not terminate; walked %q", walked)
		}
		resp, err := http.Get(current.String())
		if err != nil {
			t.Fatalf("GET %s: %v", current, err)
		}
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET %s: status = %d, want 200", current, resp.StatusCode)
		}
		var env struct {
			Items []memstore.Fact `json:"items"`
		}
		decodeJSON(t, resp, &env)
		walked += contentsOf(env.Items)
		lastLink, lastURL = resp.Header.Get("Link"), current

		m := next.FindStringSubmatch(lastLink)
		if m == nil {
			break
		}
		ref, err := url.Parse(m[1])
		if err != nil {
			t.Fatalf("Link target %q: %v", m[1], err)
		}
		current = current.ResolveReference(ref)
	}
	if walked != "abcde" {
		t.Errorf("walk by rel=next = %q, want %q", walked, "abcde")
	}

	// And back one page from the last.
	m := prev.FindStringSubmatch(lastLink)
	if m == nil {
		t.Fatalf("last page has no rel=prev: Link = %q", lastLink)
	}
	ref, err := url.Parse(m[1])
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.Get(lastURL.ResolveReference(ref).String())
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("following rel=prev: status = %d, want 200", resp.StatusCode)
	}
	var env struct {
		Items []memstore.Fact `json:"items"`
	}
	decodeJSON(t, resp, &env)
	if got := contentsOf(env.Items); got != "cd" {
		t.Errorf("page before the last = %q, want %q", got, "cd")
	}
}

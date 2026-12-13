package httpapi

import (
	"net/http"
	"net/url"
	"strconv"

	"github.com/infodancer/web/paging"
	"github.com/matthewjhunter/memstore"
)

// Page size bounds for a list endpoint when the request asks for a page with
// ?size=. A request without it is not paged and is bounded only by ?limit=.
const (
	listDefaultPageSize = 50
	listMaxPageSize     = 200
)

// serveList answers a list endpoint. Every endpoint that returns a list goes
// through it, so they all read the same parameters and answer in the same two
// shapes:
//
//   - With ?size= the response is one page: the shared paging envelope
//     ({items, offset, page_size, has_prev, has_next}) and an RFC 8288 Link
//     header carrying the same prev/next signal as query-only references.
//     ?offset= picks the page.
//   - Without it the response is the bare JSON array these endpoints have
//     always returned, capped by ?limit= and skipped by ?offset= when given.
//
// fetch reads the rows of one window. It is handed the window to apply in its
// query: serveList never trims a larger result, so the cost of a request is
// the cost of the rows it returns, plus the one row Paginate reads past a page
// to learn whether another follows.
//
// Unreadable paging values are clamped, as the paging package does wherever it
// is used. Asking for a page two ways at once (?limit= with ?size=) is a 400.
func serveList[T any](w http.ResponseWriter, r *http.Request, fetch func(memstore.Window) ([]T, error)) {
	q := r.URL.Query()
	paged := q.Has("size")
	if paged && q.Has("limit") {
		writeError(w, http.StatusBadRequest, "limit and size are two ways to ask for a page: send one")
		return
	}
	pp := paging.ParseParams(r, listDefaultPageSize, listMaxPageSize)

	if !paged {
		win := memstore.Window{Offset: pp.Offset}
		if n, err := strconv.Atoi(q.Get("limit")); err == nil && n > 0 {
			win.Limit = n
		}
		items, err := fetch(win)
		if err != nil {
			writeStoreError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, items)
		return
	}

	page, err := paging.Paginate(pp, func(limit, offset int) ([]T, error) {
		return fetch(memstore.Window{Limit: limit, Offset: offset})
	})
	if err != nil {
		writeStoreError(w, err)
		return
	}
	// The Link targets carry the query alone ("?offset=50&size=25"), which a
	// client resolves against the URL it requested, keeping that URL's path.
	// They must not name a path: the API is mounted under a prefix it cannot
	// see (Mount strips it), so r.URL.Path here is not the path the client
	// used, and a target built from it leads outside the mount.
	if link := page.LinkHeader(&url.URL{RawQuery: r.URL.RawQuery}); link != "" {
		w.Header().Set("Link", link)
	}
	writeJSON(w, http.StatusOK, page)
}

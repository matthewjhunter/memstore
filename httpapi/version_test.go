package httpapi_test

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/matthewjhunter/memstore/httpapi"
	"github.com/matthewjhunter/memstore/internal/teststore"
)

// The daemon names its version in the Server header, and only to a caller it
// has authenticated: a version is what an attacker matches against a list of
// known flaws, so it is not handed to whoever asks.
func TestServerHeaderAnnouncesVersionToAuthenticatedCallersOnly(t *testing.T) {
	embedder := &mockEmbedder{dim: 4}
	store := teststore.New(t, embedder, "test")
	h := httpapi.New(store, embedder, "secret", httpapi.WithVersion("v9.8.7"))

	get := func(path, bearer string) *http.Response {
		req := httptest.NewRequest("GET", path, nil)
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		return w.Result()
	}

	if got := get("/v1/facts", "secret").Header.Get("Server"); got != "memstored/v9.8.7" {
		t.Errorf("authenticated: Server = %q, want %q", got, "memstored/v9.8.7")
	}
	// An authenticated request that fails still came from a known caller.
	if got := get("/v1/facts?sort=nope", "secret").Header.Get("Server"); got != "memstored/v9.8.7" {
		t.Errorf("authenticated 400: Server = %q, want %q", got, "memstored/v9.8.7")
	}
	for name, resp := range map[string]*http.Response{
		"wrong key":       get("/v1/facts", "wrong"),
		"no key":          get("/v1/facts", ""),
		"health, no key":  get("/v1/health", ""),
		"health with key": get("/v1/health", "secret"),
	} {
		if got := resp.Header.Get("Server"); got != "" {
			t.Errorf("%s: Server = %q, want none", name, got)
		}
	}
}

// A deployment with no authentication has no authenticated callers, and a
// handler given no version has nothing to announce.
func TestServerHeaderAbsentWithoutAuthOrVersion(t *testing.T) {
	embedder := &mockEmbedder{dim: 4}
	for name, h := range map[string]*httpapi.Handler{
		"no auth configured": httpapi.New(teststore.New(t, embedder, "test"), embedder, "", httpapi.WithVersion("v9.8.7")),
		"no version":         httpapi.New(teststore.New(t, embedder, "test"), embedder, "secret"),
	} {
		req := httptest.NewRequest("GET", "/v1/facts", nil)
		req.Header.Set("Authorization", "Bearer secret")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if got := w.Result().Header.Get("Server"); got != "" {
			t.Errorf("%s: Server = %q, want none", name, got)
		}
	}
}

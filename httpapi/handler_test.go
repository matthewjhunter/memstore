package httpapi_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/matthewjhunter/go-embedding"
	"github.com/matthewjhunter/memstore"
	"github.com/matthewjhunter/memstore/httpapi"
	"github.com/matthewjhunter/memstore/internal/teststore"
)

type mockEmbedder struct {
	dim int
}

func (m *mockEmbedder) Embed(_ context.Context, texts []string) ([][]float32, error) {
	result := make([][]float32, len(texts))
	for i := range texts {
		emb := make([]float32, m.dim)
		for j := range emb {
			emb[j] = float32(i+1) * 0.1 * float32(j+1)
		}
		result[i] = emb
	}
	return result, nil
}

func (m *mockEmbedder) Model() string { return "mock" }

func (m *mockEmbedder) Fingerprint() embedding.Fingerprint {
	return embedding.Fingerprint{Model: "mock", Dim: m.dim}
}

func newTestHandler(t *testing.T) (*httpapi.Handler, teststore.Store) {
	t.Helper()
	embedder := &mockEmbedder{dim: 4}
	store := teststore.New(t, embedder, "test")

	return httpapi.New(store, embedder, ""), store
}

func doJSON(t *testing.T, handler http.Handler, method, path string, body any) *http.Response {
	t.Helper()
	var r io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		r = bytes.NewReader(b)
	}
	req := httptest.NewRequest(method, path, r)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	return w.Result()
}

func decodeJSON(t *testing.T, resp *http.Response, v any) {
	t.Helper()
	defer resp.Body.Close()
	if err := json.NewDecoder(resp.Body).Decode(v); err != nil {
		t.Fatalf("decode response: %v", err)
	}
}

// --- Insert and Get ---

func TestInsertAndGet(t *testing.T) {
	h, _ := newTestHandler(t)

	resp := doJSON(t, h, "POST", "/v1/facts", map[string]any{
		"content":  "memstore uses SQLite",
		"subject":  "memstore",
		"category": "project",
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("insert: expected 201, got %d", resp.StatusCode)
	}
	var created map[string]any
	decodeJSON(t, resp, &created)
	id := int64(created["id"].(float64))
	if id == 0 {
		t.Fatal("expected non-zero id")
	}

	resp = doJSON(t, h, "GET", "/v1/facts/"+itoa(id), nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("get: expected 200, got %d", resp.StatusCode)
	}
	var fact memstore.Fact
	decodeJSON(t, resp, &fact)
	if fact.Content != "memstore uses SQLite" {
		t.Fatalf("expected content 'memstore uses SQLite', got %q", fact.Content)
	}
}

func TestInsert_MissingFields(t *testing.T) {
	h, _ := newTestHandler(t)
	resp := doJSON(t, h, "POST", "/v1/facts", map[string]string{
		"content": "no subject",
	})
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d", resp.StatusCode)
	}
}

func TestGet_NotFound(t *testing.T) {
	h, _ := newTestHandler(t)
	resp := doJSON(t, h, "GET", "/v1/facts/999", nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404, got %d", resp.StatusCode)
	}
}

// --- List ---

func TestList(t *testing.T) {
	h, _ := newTestHandler(t)

	doJSON(t, h, "POST", "/v1/facts", map[string]any{
		"content": "fact one", "subject": "test", "category": "note",
	})
	doJSON(t, h, "POST", "/v1/facts", map[string]any{
		"content": "fact two", "subject": "test", "category": "project",
	})

	resp := doJSON(t, h, "GET", "/v1/facts?subject=test", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200, got %d", resp.StatusCode)
	}
	var facts []memstore.Fact
	decodeJSON(t, resp, &facts)
	if len(facts) != 2 {
		t.Fatalf("expected 2 facts, got %d", len(facts))
	}

	// Filter by category
	resp = doJSON(t, h, "GET", "/v1/facts?subject=test&category=note", nil)
	decodeJSON(t, resp, &facts)
	if len(facts) != 1 {
		t.Fatalf("expected 1 fact with category=note, got %d", len(facts))
	}
}

// --- Delete ---

func TestDelete(t *testing.T) {
	h, _ := newTestHandler(t)

	resp := doJSON(t, h, "POST", "/v1/facts", map[string]any{
		"content": "to delete", "subject": "test",
	})
	var created map[string]any
	decodeJSON(t, resp, &created)
	id := int64(created["id"].(float64))

	resp = doJSON(t, h, "DELETE", "/v1/facts/"+itoa(id), nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("delete: expected 200, got %d", resp.StatusCode)
	}

	resp = doJSON(t, h, "GET", "/v1/facts/"+itoa(id), nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("get after delete: expected 404, got %d", resp.StatusCode)
	}
}

// Deleting a fact that superseded another is a conflict with the stored state,
// not a server fault, and the body says what to do without quoting the
// database (#266).
func TestDelete_SupersedingFactIs409(t *testing.T) {
	h, store := newTestHandler(t)
	ctx := context.Background()

	oldID, err := store.Insert(ctx, memstore.Fact{Content: "v1", Subject: "chain"})
	if err != nil {
		t.Fatal(err)
	}
	newID, err := store.Insert(ctx, memstore.Fact{Content: "v2", Subject: "chain"})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Supersede(ctx, oldID, newID); err != nil {
		t.Fatal(err)
	}

	resp := doJSON(t, h, "DELETE", "/v1/facts/"+itoa(newID), nil)
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("delete of a superseding fact: status = %d, want 409", resp.StatusCode)
	}
	var body map[string]string
	decodeJSON(t, resp, &body)
	if want := "fact " + itoa(oldID); !strings.Contains(body["error"], want) {
		t.Errorf("error %q does not name the superseded %s", body["error"], want)
	}
	for _, leak := range []string{"fkey", "constraint", "SQLSTATE", "superseded_by", "memstore_facts"} {
		if strings.Contains(body["error"], leak) {
			t.Errorf("error %q leaks store detail %q", body["error"], leak)
		}
	}
}

// --- Confirm ---

func TestConfirm(t *testing.T) {
	h, _ := newTestHandler(t)

	resp := doJSON(t, h, "POST", "/v1/facts", map[string]any{
		"content": "confirm me", "subject": "test",
	})
	var created map[string]any
	decodeJSON(t, resp, &created)
	id := int64(created["id"].(float64))

	resp = doJSON(t, h, "POST", "/v1/facts/"+itoa(id)+"/confirm", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("confirm: expected 200, got %d", resp.StatusCode)
	}
}

// --- ActiveCount ---

func TestActiveCount(t *testing.T) {
	h, _ := newTestHandler(t)

	resp := doJSON(t, h, "GET", "/v1/facts/count", nil)
	var result map[string]any
	decodeJSON(t, resp, &result)
	if result["count"].(float64) != 0 {
		t.Fatalf("expected 0 count, got %v", result["count"])
	}

	doJSON(t, h, "POST", "/v1/facts", map[string]any{
		"content": "one", "subject": "test",
	})
	resp = doJSON(t, h, "GET", "/v1/facts/count", nil)
	decodeJSON(t, resp, &result)
	if result["count"].(float64) != 1 {
		t.Fatalf("expected 1, got %v", result["count"])
	}
}

// --- Auth ---

// stubVerifier accepts a single token and binds it to a fixed Identity.
type stubVerifier struct {
	wantToken string
	id        httpapi.Identity
}

func (s stubVerifier) VerifyToken(_ context.Context, token string) (httpapi.Identity, error) {
	if token != s.wantToken {
		return httpapi.Identity{}, errors.New("invalid")
	}
	return s.id, nil
}

func TestAuth_TokenVerifier(t *testing.T) {
	embedder := &mockEmbedder{dim: 4}
	store := teststore.New(t, embedder, "test")

	verifier := stubVerifier{
		wantToken: "mst_alice",
		id:        httpapi.Identity{Name: "alice-laptop", Scopes: []string{"read"}, Source: "bearer"},
	}
	// When verifier is set, legacy apiKey is ignored.
	h := httpapi.New(store, embedder, "ignored-legacy-key", httpapi.WithTokenVerifier(verifier))

	// Wrong token: 401.
	req := httptest.NewRequest("GET", "/v1/facts/count", nil)
	req.Header.Set("Authorization", "Bearer mst_other")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("wrong token: expected 401, got %d", w.Code)
	}

	// Missing header: 401.
	req = httptest.NewRequest("GET", "/v1/facts/count", nil)
	w = httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("missing auth: expected 401, got %d", w.Code)
	}

	// Right token: 200, and the legacy apiKey is NOT honored.
	req = httptest.NewRequest("GET", "/v1/facts/count", nil)
	req.Header.Set("Authorization", "Bearer mst_alice")
	w = httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("right token: expected 200, got %d", w.Code)
	}

	req = httptest.NewRequest("GET", "/v1/facts/count", nil)
	req.Header.Set("Authorization", "Bearer ignored-legacy-key")
	w = httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("legacy key with verifier set: expected 401, got %d", w.Code)
	}
}

func TestAuth_Required(t *testing.T) {
	embedder := &mockEmbedder{dim: 4}
	store := teststore.New(t, embedder, "test")

	h := httpapi.New(store, embedder, "secret-key")

	// No auth header
	resp := doJSON(t, h, "GET", "/v1/facts/count", nil)
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 without auth, got %d", resp.StatusCode)
	}

	// Wrong key
	req := httptest.NewRequest("GET", "/v1/facts/count", nil)
	req.Header.Set("Authorization", "Bearer wrong-key")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 with wrong key, got %d", w.Code)
	}

	// Correct key
	req = httptest.NewRequest("GET", "/v1/facts/count", nil)
	req.Header.Set("Authorization", "Bearer secret-key")
	w = httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200 with correct key, got %d", w.Code)
	}
}

// --- Links ---

func TestLinkFacts(t *testing.T) {
	h, _ := newTestHandler(t)

	r1 := doJSON(t, h, "POST", "/v1/facts", map[string]any{
		"content": "room A", "subject": "dungeon",
	})
	r2 := doJSON(t, h, "POST", "/v1/facts", map[string]any{
		"content": "room B", "subject": "dungeon",
	})
	var c1, c2 map[string]any
	decodeJSON(t, r1, &c1)
	decodeJSON(t, r2, &c2)
	id1 := int64(c1["id"].(float64))
	id2 := int64(c2["id"].(float64))

	resp := doJSON(t, h, "POST", "/v1/links", map[string]any{
		"source_id": id1, "target_id": id2, "link_type": "passage", "label": "north door",
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("link: expected 201, got %d", resp.StatusCode)
	}
	var linkResult map[string]any
	decodeJSON(t, resp, &linkResult)
	linkID := int64(linkResult["id"].(float64))

	// GetLinks
	resp = doJSON(t, h, "GET", "/v1/facts/"+itoa(id1)+"/links", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("get links: expected 200, got %d", resp.StatusCode)
	}
	var links []memstore.Link
	decodeJSON(t, resp, &links)
	if len(links) != 1 {
		t.Fatalf("expected 1 link, got %d", len(links))
	}

	// DeleteLink
	resp = doJSON(t, h, "DELETE", "/v1/links/"+itoa(linkID), nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("delete link: expected 200, got %d", resp.StatusCode)
	}
}

// --- Health ---

func TestHealth(t *testing.T) {
	h, _ := newTestHandler(t)
	resp := doJSON(t, h, "GET", "/v1/health", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200, got %d", resp.StatusCode)
	}
	var result map[string]any
	decodeJSON(t, resp, &result)
	if result["status"] != "healthy" {
		t.Fatalf("expected status=healthy, got %v", result["status"])
	}
}

func TestHealth_NoAuth(t *testing.T) {
	embedder := &mockEmbedder{dim: 4}
	store := teststore.New(t, embedder, "test")

	h := httpapi.New(store, embedder, "secret-key")

	// Health should work without auth header
	resp := doJSON(t, h, "GET", "/v1/health", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 for unauthenticated health, got %d", resp.StatusCode)
	}
}

func itoa(id int64) string {
	return fmt.Sprintf("%d", id)
}

// newTestHandlerWith builds a Handler like newTestHandler but accepts extra
// HandlerOpts so individual tests can override defaults (e.g. body cap).
// newTestHandlerWithSession is newTestHandler plus a session store, for the
// handlers that record through one.
func newTestHandlerWithSession(t *testing.T, ss memstore.SessionStore) (*httpapi.Handler, teststore.Store) {
	t.Helper()
	embedder := &mockEmbedder{dim: 4}
	store := teststore.New(t, embedder, "test")
	return httpapi.New(store, embedder, "", httpapi.WithSessionStore(ss)), store
}

func newTestHandlerWith(t *testing.T, opts ...httpapi.HandlerOpt) *httpapi.Handler {
	t.Helper()
	embedder := &mockEmbedder{dim: 4}
	store := teststore.New(t, embedder, "test")
	return httpapi.New(store, embedder, "", opts...)
}

func TestBodyLimit_OversizedRequestRejected(t *testing.T) {
	h := newTestHandlerWith(t, httpapi.WithMaxBodyBytes(1024))

	// Build a JSON body that exceeds 1024 bytes.
	big := map[string]any{
		"content":  string(bytes.Repeat([]byte("x"), 2000)),
		"subject":  "test",
		"category": "note",
	}
	b, _ := json.Marshal(big)
	req := httptest.NewRequest("POST", "/v1/facts", bytes.NewReader(b))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)

	if w.Result().StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("expected 413, got %d", w.Result().StatusCode)
	}
}

func TestBodyLimit_NormalRequestPasses(t *testing.T) {
	h := newTestHandlerWith(t, httpapi.WithMaxBodyBytes(1024))

	resp := doJSON(t, h, "POST", "/v1/facts", map[string]any{
		"content":  "small fact",
		"subject":  "test",
		"category": "note",
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("expected 201, got %d", resp.StatusCode)
	}
}

// An import carries facts over with their original created_at. Absent, the
// store stamps now, as before.
func TestInsert_HonoursCreatedAtWhenGiven(t *testing.T) {
	h, store := newTestHandler(t)
	ctx := context.Background()
	created := time.Date(2025, 6, 15, 12, 0, 0, 0, time.UTC)

	resp := doJSON(t, h, "POST", "/v1/facts", map[string]any{
		"content": "moved over", "subject": "s", "category": "note", "created_at": created,
	})
	var out struct{ ID int64 }
	json.NewDecoder(resp.Body).Decode(&out)
	resp.Body.Close()
	got, err := store.Get(ctx, out.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !got.CreatedAt.Equal(created) {
		t.Errorf("created_at = %v, want %v", got.CreatedAt, created)
	}

	resp = doJSON(t, h, "POST", "/v1/facts", map[string]any{"content": "fresh", "subject": "s", "category": "note"})
	json.NewDecoder(resp.Body).Decode(&out)
	resp.Body.Close()
	fresh, _ := store.Get(ctx, out.ID)
	if time.Since(fresh.CreatedAt) > time.Minute {
		t.Errorf("created_at without the field = %v, want about now", fresh.CreatedAt)
	}
}

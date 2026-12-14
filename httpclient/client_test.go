package httpclient_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/matthewjhunter/go-embedding"
	"github.com/matthewjhunter/memstore"
	"github.com/matthewjhunter/memstore/httpapi"
	"github.com/matthewjhunter/memstore/httpclient"
	"github.com/matthewjhunter/memstore/internal/teststore"
	_ "modernc.org/sqlite"
)

type mockEmbedder struct{ dim int }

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

func newTestClient(t *testing.T) *httpclient.Client {
	t.Helper()
	embedder := &mockEmbedder{dim: 4}
	store := teststore.New(t, embedder, "test")

	handler := httpapi.New(store, embedder, "")
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)

	return httpclient.New(srv.URL, "")
}

func TestClient_InsertAndGet(t *testing.T) {
	c := newTestClient(t)
	ctx := context.Background()

	id, err := c.Insert(ctx, memstore.Fact{
		Content:  "memstore uses SQLite",
		Subject:  "memstore",
		Category: "project",
	})
	if err != nil {
		t.Fatal(err)
	}
	if id == 0 {
		t.Fatal("expected non-zero id")
	}

	f, err := c.Get(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if f == nil {
		t.Fatal("expected fact, got nil")
		return // SA5011: newer staticcheck misses that Fatal terminates
	}
	if f.Content != "memstore uses SQLite" {
		t.Fatalf("expected 'memstore uses SQLite', got %q", f.Content)
	}
}

func TestClient_GetNotFound(t *testing.T) {
	c := newTestClient(t)
	f, err := c.Get(context.Background(), 999)
	if err != nil {
		t.Fatal(err)
	}
	if f != nil {
		t.Fatalf("expected nil for missing fact, got %+v", f)
	}
}

func TestClient_List(t *testing.T) {
	c := newTestClient(t)
	ctx := context.Background()

	c.Insert(ctx, memstore.Fact{Content: "fact one", Subject: "test", Category: "note"})
	c.Insert(ctx, memstore.Fact{Content: "fact two", Subject: "test", Category: "project"})

	facts, err := c.List(ctx, memstore.QueryOpts{Subject: "test", OnlyActive: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(facts) != 2 {
		t.Fatalf("expected 2 facts, got %d", len(facts))
	}

	// Filter by category
	facts, err = c.List(ctx, memstore.QueryOpts{Subject: "test", Category: "note", OnlyActive: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(facts) != 1 {
		t.Fatalf("expected 1 note, got %d", len(facts))
	}
}

// TestClient_List_FiltersCrossWire is a broad regression test that exercises every
// QueryOpts filter dimension through the HTTP boundary. Each filter must actually
// narrow results -- if Client.List forgets to serialize a field or handleList forgets
// to parse it, that filter silently returns the full unfiltered set, which is what
// just bit memory_task_list and memory_list in production. Add a new sub-test whenever
// a new filter dimension is added to QueryOpts.
func TestClient_List_FiltersCrossWire(t *testing.T) {
	c := newTestClient(t)
	ctx := context.Background()

	// Corpus designed so each sub-test's filter narrows the universe to exactly
	// the fact whose Content begins with "match-".
	mustInsert := func(f memstore.Fact) int64 {
		id, err := c.Insert(ctx, f)
		if err != nil {
			t.Fatalf("insert %q: %v", f.Content, err)
		}
		return id
	}

	matchSubject := mustInsert(memstore.Fact{
		Content: "match-subject", Subject: "alpha", Category: "note",
	})
	mustInsert(memstore.Fact{Content: "miss-subject", Subject: "beta", Category: "note"})

	matchCategory := mustInsert(memstore.Fact{
		Content: "match-category", Subject: "shared", Category: "world",
	})
	mustInsert(memstore.Fact{Content: "miss-category", Subject: "shared", Category: "preference"})

	matchKind := mustInsert(memstore.Fact{
		Content: "match-kind", Subject: "kindtest", Category: "note", Kind: "convention",
	})
	mustInsert(memstore.Fact{Content: "miss-kind", Subject: "kindtest", Category: "note", Kind: "decision"})

	matchSubsystem := mustInsert(memstore.Fact{
		Content: "match-subsystem", Subject: "sub", Category: "note", Subsystem: "feeds",
	})
	mustInsert(memstore.Fact{Content: "miss-subsystem", Subject: "sub", Category: "note", Subsystem: "auth"})

	matchMetadata := mustInsert(memstore.Fact{
		Content: "match-metadata", Subject: "meta", Category: "note",
		Metadata: json.RawMessage(`{"status":"completed"}`),
	})
	mustInsert(memstore.Fact{
		Content: "miss-metadata", Subject: "meta", Category: "note",
		Metadata: json.RawMessage(`{"status":"pending"}`),
	})

	matchIDs := mustInsert(memstore.Fact{Content: "match-ids", Subject: "ids", Category: "note"})
	mustInsert(memstore.Fact{Content: "miss-ids", Subject: "ids", Category: "note"})

	cases := []struct {
		name     string
		opts     memstore.QueryOpts
		wantID   int64
		wantStub string // prefix of wantID's Content, used in the assertion failure message
	}{
		{
			name:     "subject",
			opts:     memstore.QueryOpts{Subject: "alpha", OnlyActive: true},
			wantID:   matchSubject,
			wantStub: "match-subject",
		},
		{
			name:     "category",
			opts:     memstore.QueryOpts{Category: "world", OnlyActive: true},
			wantID:   matchCategory,
			wantStub: "match-category",
		},
		{
			name:     "kind",
			opts:     memstore.QueryOpts{Kind: "convention", OnlyActive: true},
			wantID:   matchKind,
			wantStub: "match-kind",
		},
		{
			name:     "subsystem",
			opts:     memstore.QueryOpts{Subsystem: "feeds", OnlyActive: true},
			wantID:   matchSubsystem,
			wantStub: "match-subsystem",
		},
		{
			name: "metadata",
			opts: memstore.QueryOpts{
				OnlyActive: true,
				MetadataFilters: []memstore.MetadataFilter{
					{Key: "status", Op: "=", Value: "completed"},
				},
			},
			wantID:   matchMetadata,
			wantStub: "match-metadata",
		},
		{
			name:     "ids",
			opts:     memstore.QueryOpts{IDs: []int64{matchIDs}, OnlyActive: true},
			wantID:   matchIDs,
			wantStub: "match-ids",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			facts, err := c.List(ctx, tc.opts)
			if err != nil {
				t.Fatalf("List: %v", err)
			}
			if len(facts) != 1 {
				ids := make([]int64, len(facts))
				for i, f := range facts {
					ids[i] = f.ID
				}
				t.Fatalf("filter %q did not narrow results: expected 1 fact (id=%d, %s), got %d facts %v -- likely the filter was silently dropped between client and server",
					tc.name, tc.wantID, tc.wantStub, len(facts), ids)
			}
			if facts[0].ID != tc.wantID {
				t.Errorf("filter %q returned the wrong fact: got id=%d, want id=%d (%s)",
					tc.name, facts[0].ID, tc.wantID, tc.wantStub)
			}
		})
	}
}

// TestClient_Search_FiltersCrossWire mirrors TestClient_List_FiltersCrossWire for the
// search path. searchBody and the /v1/search handler must both serialize and parse every
// SearchOpts filter dimension, or the filter silently no-ops. Add a sub-test when adding
// a new filter to SearchOpts.
func TestClient_Search_FiltersCrossWire(t *testing.T) {
	c := newTestClient(t)
	ctx := context.Background()

	mustInsert := func(f memstore.Fact) int64 {
		id, err := c.Insert(ctx, f)
		if err != nil {
			t.Fatalf("insert %q: %v", f.Content, err)
		}
		return id
	}

	// All facts share the search term "widget" so FTS matches all of them; the filter
	// must do the narrowing.
	matchMetadata := mustInsert(memstore.Fact{
		Content: "widget completed task", Subject: "metasearch", Category: "note",
		Metadata: json.RawMessage(`{"status":"completed"}`),
	})
	mustInsert(memstore.Fact{
		Content: "widget pending task", Subject: "metasearch", Category: "note",
		Metadata: json.RawMessage(`{"status":"pending"}`),
	})

	results, err := c.Search(ctx, "widget", memstore.SearchOpts{
		OnlyActive: true,
		Subject:    "metasearch",
		MetadataFilters: []memstore.MetadataFilter{
			{Key: "status", Op: "=", Value: "completed"},
		},
	})
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if len(results) != 1 {
		ids := make([]int64, len(results))
		for i, r := range results {
			ids[i] = r.Fact.ID
		}
		t.Fatalf("metadata filter on Search did not narrow results: expected 1 fact (id=%d), got %d %v -- likely dropped between client and server",
			matchMetadata, len(results), ids)
	}
	if results[0].Fact.ID != matchMetadata {
		t.Errorf("Search returned wrong fact: got id=%d, want id=%d", results[0].Fact.ID, matchMetadata)
	}
}

func TestClient_Delete(t *testing.T) {
	c := newTestClient(t)
	ctx := context.Background()

	id, _ := c.Insert(ctx, memstore.Fact{Content: "delete me", Subject: "test"})
	if err := c.Delete(ctx, id); err != nil {
		t.Fatal(err)
	}
	f, err := c.Get(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if f != nil {
		t.Fatal("expected nil after delete")
	}
}

func TestClient_ActiveCount(t *testing.T) {
	c := newTestClient(t)
	ctx := context.Background()

	count, err := c.ActiveCount(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Fatalf("expected 0, got %d", count)
	}

	c.Insert(ctx, memstore.Fact{Content: "one", Subject: "test"})
	count, _ = c.ActiveCount(ctx)
	if count != 1 {
		t.Fatalf("expected 1, got %d", count)
	}
}

// TestClient_Breakdown exercises the aggregate over a real HTTP round trip:
// route wiring, JSON encode/decode, and the empty-kind exclusion holding across
// the wire. It cannot catch a JSON tag mismatch -- both ends marshal the same
// FactBreakdown, so a renamed tag moves both sides together -- but it does fail
// if the route stops resolving, which is the live risk given that
// /v1/facts/breakdown has to out-specify /v1/facts/{id}.
func TestClient_Breakdown(t *testing.T) {
	c := newTestClient(t)
	ctx := context.Background()

	c.Insert(ctx, memstore.Fact{Content: "one", Subject: "alpha", Category: "note", Kind: "decision"})
	c.Insert(ctx, memstore.Fact{Content: "two", Subject: "alpha", Category: "note"})
	c.Insert(ctx, memstore.Fact{Content: "three", Subject: "beta", Category: "project"})

	bd, err := c.Breakdown(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if got := bd.Subjects["alpha"]; got != 2 {
		t.Errorf("Subjects[alpha] = %d, want 2", got)
	}
	if got := bd.Subjects["beta"]; got != 1 {
		t.Errorf("Subjects[beta] = %d, want 1", got)
	}
	if got := bd.Categories["note"]; got != 2 {
		t.Errorf("Categories[note] = %d, want 2", got)
	}
	if got := bd.Kinds["decision"]; got != 1 {
		t.Errorf("Kinds[decision] = %d, want 1", got)
	}
	if _, ok := bd.Kinds[""]; ok {
		t.Error("Kinds carries an empty-kind bucket; it should be dropped in SQL")
	}
}

// TestClient_NotFoundSentinel pins the sentinel across the HTTP boundary. The
// MCP server runs against the daemon in the deployed configuration, so a
// sentinel that only survives in-process would leave every miss looking like a
// store outage exactly where it matters (#165).
// A refused delete keeps its sentinel across the hop, so a caller over the
// client can tell "delete something else first" from an outage, as it can
// in-process.
func TestClient_DeleteSupersedingFactIsErrConflict(t *testing.T) {
	c := newTestClient(t)
	ctx := context.Background()

	oldID, err := c.Insert(ctx, memstore.Fact{Content: "v1", Subject: "chain"})
	if err != nil {
		t.Fatal(err)
	}
	newID, err := c.Insert(ctx, memstore.Fact{Content: "v2", Subject: "chain"})
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Supersede(ctx, oldID, newID); err != nil {
		t.Fatal(err)
	}

	err = c.Delete(ctx, newID)
	if !errors.Is(err, memstore.ErrConflict) {
		t.Fatalf("Delete of a superseding fact: err = %v, want ErrConflict", err)
	}
	if errors.Is(err, memstore.ErrNotFound) {
		t.Errorf("a conflict reads as ErrNotFound: %v", err)
	}
}

func TestClient_NotFoundSentinel(t *testing.T) {
	c := newTestClient(t)
	ctx := context.Background()

	const missing = int64(999999)

	cases := []struct {
		name string
		op   func() error
	}{
		{"Delete", func() error { return c.Delete(ctx, missing) }},
		{"Confirm", func() error { return c.Confirm(ctx, missing) }},
		{"UpdateMetadata", func() error { return c.UpdateMetadata(ctx, missing, map[string]any{"k": "v"}) }},
		{"DeleteLink", func() error { return c.DeleteLink(ctx, missing) }},
		{"UpdateLink", func() error { return c.UpdateLink(ctx, missing, "label", nil) }},
		{"LinkFacts", func() error {
			_, err := c.LinkFacts(ctx, missing, missing, "reference", false, "", nil)
			return err
		}},
		{"Supersede", func() error { return c.Supersede(ctx, missing, missing) }},
		{"History", func() error {
			_, err := c.History(ctx, missing, "")
			return err
		}},
	}

	for _, tc := range cases {
		err := tc.op()
		if err == nil {
			t.Errorf("%s: expected an error, got nil", tc.name)
			continue
		}
		if !errors.Is(err, memstore.ErrNotFound) {
			t.Errorf("%s: errors.Is(err, ErrNotFound) = false; err = %v", tc.name, err)
		}
	}
}

// TestClient_ExplicitZeroThresholdCrossesTheWire pins the distinction the
// pointer exists for. A zero threshold means "no floor"; an omitted one means
// "use the server's". While the field was a plain float64 the two were the same
// value on the wire, so once a default floor existed a caller could no longer
// turn it off -- and memory_rerank_settings documents threshold 0 as exactly
// that (#163).
func TestClient_ExplicitZeroThresholdCrossesTheWire(t *testing.T) {
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewDecoder(r.Body).Decode(&gotBody)
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte("[]"))
	}))
	defer srv.Close()

	c := httpclient.New(srv.URL, "")
	ctx := context.Background()

	zero := 0.0
	if _, err := c.Search(ctx, "q", memstore.SearchOpts{
		RerankMode: memstore.RerankBalanced, RerankThreshold: &zero,
	}); err != nil {
		t.Fatal(err)
	}
	v, ok := gotBody["rerank_threshold"]
	if !ok {
		t.Fatal("explicit zero threshold was not sent; the server cannot tell it from unset")
	}
	if v.(float64) != 0 {
		t.Errorf("rerank_threshold = %v, want 0", v)
	}

	// Omitted stays omitted, so the server applies its own configured floor.
	gotBody = nil
	if _, err := c.Search(ctx, "q", memstore.SearchOpts{RerankMode: memstore.RerankBalanced}); err != nil {
		t.Fatal(err)
	}
	if _, ok := gotBody["rerank_threshold"]; ok {
		t.Error("an unset threshold was sent; the server would treat it as an explicit override")
	}
}

func TestClient_Supersede(t *testing.T) {
	c := newTestClient(t)
	ctx := context.Background()

	id1, _ := c.Insert(ctx, memstore.Fact{Content: "v1", Subject: "test"})
	id2, _ := c.Insert(ctx, memstore.Fact{Content: "v2", Subject: "test"})

	if err := c.Supersede(ctx, id1, id2); err != nil {
		t.Fatal(err)
	}

	// Only active should return 1
	facts, _ := c.List(ctx, memstore.QueryOpts{Subject: "test", OnlyActive: true})
	if len(facts) != 1 {
		t.Fatalf("expected 1 active fact, got %d", len(facts))
	}
	if facts[0].ID != id2 {
		t.Fatalf("expected id %d, got %d", id2, facts[0].ID)
	}
}

func TestClient_InsertWithMetadata(t *testing.T) {
	c := newTestClient(t)
	ctx := context.Background()

	meta := map[string]any{"agent_name": "debugger", "domains": []string{"debug"}}
	metaJSON, _ := json.Marshal(meta)
	id, err := c.Insert(ctx, memstore.Fact{
		Content:   "debug agent",
		Subject:   "global",
		Category:  "project",
		Kind:      "convention",
		Subsystem: "agent-routing",
		Metadata:  metaJSON,
	})
	if err != nil {
		t.Fatal(err)
	}

	f, _ := c.Get(ctx, id)
	if f.Kind != "convention" {
		t.Fatalf("expected kind=convention, got %q", f.Kind)
	}
	if f.Subsystem != "agent-routing" {
		t.Fatalf("expected subsystem=agent-routing, got %q", f.Subsystem)
	}
}

func TestClient_Links(t *testing.T) {
	c := newTestClient(t)
	ctx := context.Background()

	id1, _ := c.Insert(ctx, memstore.Fact{Content: "room A", Subject: "dungeon"})
	id2, _ := c.Insert(ctx, memstore.Fact{Content: "room B", Subject: "dungeon"})

	linkID, err := c.LinkFacts(ctx, id1, id2, "passage", false, "north door", nil)
	if err != nil {
		t.Fatal(err)
	}
	if linkID == 0 {
		t.Fatal("expected non-zero link id")
	}

	links, err := c.GetLinks(ctx, id1, memstore.LinkBoth)
	if err != nil {
		t.Fatal(err)
	}
	if len(links) != 1 {
		t.Fatalf("expected 1 link, got %d", len(links))
	}

	if err := c.DeleteLink(ctx, linkID); err != nil {
		t.Fatal(err)
	}
}

func TestClient_Retry_TransientThenSuccess(t *testing.T) {
	attempts := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts++
		if attempts <= 2 {
			w.WriteHeader(http.StatusServiceUnavailable)
			json.NewEncoder(w).Encode(map[string]string{"error": "busy"})
			return
		}
		json.NewEncoder(w).Encode(map[string]int64{"count": 42})
	}))
	defer srv.Close()

	c := httpclient.New(srv.URL, "")
	count, err := c.ActiveCount(context.Background())
	if err != nil {
		t.Fatalf("expected success after retries, got: %v", err)
	}
	if count != 42 {
		t.Fatalf("expected count=42, got %d", count)
	}
	if attempts != 3 {
		t.Fatalf("expected 3 attempts (2 failures + 1 success), got %d", attempts)
	}
}

func TestClient_Retry_PermanentError(t *testing.T) {
	attempts := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts++
		w.WriteHeader(http.StatusNotFound)
		json.NewEncoder(w).Encode(map[string]string{"error": "not found"})
	}))
	defer srv.Close()

	c := httpclient.New(srv.URL, "")
	_, err := c.ActiveCount(context.Background())
	if err == nil {
		t.Fatal("expected error for 404")
	}
	if attempts != 1 {
		t.Fatalf("expected 1 attempt (no retry on 404), got %d", attempts)
	}
}

func TestClient_Retry_AllFail(t *testing.T) {
	attempts := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts++
		w.WriteHeader(http.StatusBadGateway)
		json.NewEncoder(w).Encode(map[string]string{"error": "upstream down"})
	}))
	defer srv.Close()

	c := httpclient.New(srv.URL, "")
	_, err := c.ActiveCount(context.Background())
	if err == nil {
		t.Fatal("expected error after all retries exhausted")
	}
	if attempts != 4 {
		t.Fatalf("expected 4 attempts (max retries), got %d", attempts)
	}
}

func TestClient_Auth(t *testing.T) {
	embedder := &mockEmbedder{dim: 4}
	store := teststore.New(t, embedder, "test")

	handler := httpapi.New(store, embedder, "test-key")
	srv := httptest.NewServer(handler)
	defer srv.Close()

	// Without key -- should fail
	bad := httpclient.New(srv.URL, "")
	_, err := bad.ActiveCount(context.Background())
	if err == nil {
		t.Fatal("expected auth error")
	}

	// With correct key -- should work
	good := httpclient.New(srv.URL, "test-key")
	_, err = good.ActiveCount(context.Background())
	if err != nil {
		t.Fatalf("expected success with correct key: %v", err)
	}
}

// The migration path off local SQLite: export the file, StoreImport the
// result through the daemon client. The source is testdata/export-source.sqlite,
// written by 0.5.0's SQLite backend (two namespaces, a supersession, a
// bidirectional link with metadata). Content, subject, category, kind,
// subsystem, metadata, created_at, supersession, and links all have to
// arrive; the counters do not travel and StoreImport says so.
func TestClient_StoreImportFromSQLiteExport(t *testing.T) {
	ctx := context.Background()

	src, err := sql.Open("sqlite", "file:../testdata/export-source.sqlite?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { src.Close() })
	created := time.Date(2025, 6, 15, 12, 0, 0, 0, time.UTC)

	data, err := memstore.Export(ctx, src)
	if err != nil {
		t.Fatalf("Export: %v", err)
	}

	client := newTestClient(t)
	res, err := memstore.StoreImport(ctx, client, data, memstore.ImportOpts{})
	if err != nil {
		t.Fatalf("StoreImport over HTTP: %v", err)
	}
	if res.Imported != 3 || res.Skipped != 0 {
		t.Fatalf("result = %+v, want 3 imported", res)
	}
	if res.Links != 1 {
		t.Fatalf("result = %+v, want 1 link imported", res)
	}

	all, err := client.List(ctx, memstore.QueryOpts{Subject: "X"})
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 2 {
		t.Fatalf("daemon holds %d alpha facts, want 2", len(all))
	}
	active, err := client.List(ctx, memstore.QueryOpts{Subject: "X", OnlyActive: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(active) != 1 || active[0].Content != "Alpha new fact" {
		t.Errorf("active after import = %+v, want only the superseding fact", active)
	}

	var old *memstore.Fact
	for i := range all {
		if all[i].Content == "Alpha old fact" {
			old = &all[i]
		}
	}
	if old == nil {
		t.Fatal("superseded fact did not arrive")
	}
	if old.SupersededBy == nil {
		t.Error("supersession was not restored")
	}
	if !old.CreatedAt.Equal(created) {
		t.Errorf("created_at = %v, want %v preserved across the wire", old.CreatedAt, created)
	}
	if old.Kind != "convention" || old.Subsystem != "auth" || old.Category != "preference" {
		t.Errorf("classification lost: kind=%q subsystem=%q category=%q", old.Kind, old.Subsystem, old.Category)
	}
	var meta map[string]any
	if err := json.Unmarshal(old.Metadata, &meta); err != nil || meta["source"] != "test" {
		t.Errorf("metadata = %s (err %v), want source=test", old.Metadata, err)
	}

	// The link crossed the wire on the daemon's ids.
	links, err := client.GetLinks(ctx, active[0].ID, memstore.LinkOutbound)
	if err != nil {
		t.Fatal(err)
	}
	if len(links) != 1 {
		t.Fatalf("links from the active fact = %d, want 1", len(links))
	}
	if links[0].TargetID != old.ID || links[0].LinkType != "related" || links[0].Label != "seeded" || !links[0].Bidirectional {
		t.Errorf("link = %+v, want -> %d related bidirectional 'seeded'", links[0], old.ID)
	}
	var lm map[string]any
	if err := json.Unmarshal(links[0].Metadata, &lm); err != nil || lm["w"] != 1.0 {
		t.Errorf("link metadata = %s (err %v), want w=1", links[0].Metadata, err)
	}
}

// List's sort, offset and kind exclusion cross the wire and come back applied.
func TestClient_ListSortOffsetExclude(t *testing.T) {
	c := newTestClient(t)
	ctx := context.Background()

	base := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	for i, f := range []struct{ content, kind string }{
		{"e", ""}, {"d", ""}, {"c", "task"}, {"b", ""}, {"a", ""},
	} {
		if _, err := c.Insert(ctx, memstore.Fact{
			Content: f.content, Subject: "paging", Category: "test", Kind: f.kind,
			CreatedAt: base.Add(-time.Duration(i) * time.Second),
		}); err != nil {
			t.Fatalf("inserting %q: %v", f.content, err)
		}
	}

	for _, tc := range []struct {
		name string
		opts memstore.QueryOpts
		want string
	}{
		{"sorted descending", memstore.QueryOpts{SortKey: "created_at", SortDesc: true}, "edcba"},
		{"second page", memstore.QueryOpts{SortKey: "created_at", Limit: 2, Offset: 2}, "cd"},
		{"offset with no limit", memstore.QueryOpts{SortKey: "created_at", Offset: 3}, "de"},
		{"kinds excluded", memstore.QueryOpts{SortKey: "created_at", ExcludeKinds: []string{"task", "absent"}, Limit: 3}, "abd"},
		{"direction alone", memstore.QueryOpts{SortDesc: true, Limit: 2}, "ab"},
	} {
		facts, err := c.List(ctx, tc.opts)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		var got string
		for _, f := range facts {
			got += f.Content
		}
		if got != tc.want {
			t.Errorf("%s: got %q, want %q", tc.name, got, tc.want)
		}
	}
}

// The windowed list methods send their window and get back exactly the rows
// the whole list has at those positions.
func TestClient_WindowedLists(t *testing.T) {
	c := newTestClient(t)
	ctx := context.Background()

	var chain []int64
	for i := 1; i <= 4; i++ {
		id, err := c.Insert(ctx, memstore.Fact{
			Content: fmt.Sprintf("v%d", i), Subject: "windowed", Category: "test", Subsystem: fmt.Sprintf("s%d", i),
		})
		if err != nil {
			t.Fatalf("insert v%d: %v", i, err)
		}
		chain = append(chain, id)
	}
	for i := 1; i < 4; i++ {
		if _, err := c.LinkFacts(ctx, chain[0], chain[i], "ref", false, fmt.Sprintf("l%d", i), nil); err != nil {
			t.Fatalf("LinkFacts: %v", err)
		}
	}

	subs, err := c.SubsystemsPage(ctx, "windowed", memstore.Window{Limit: 2, Offset: 1})
	if err != nil {
		t.Fatalf("SubsystemsPage: %v", err)
	}
	if got := strings.Join(subs, " "); got != "s2 s3" {
		t.Errorf("SubsystemsPage 2@1 = %q, want %q", got, "s2 s3")
	}

	links, err := c.LinksPage(ctx, chain[0], memstore.LinkOutbound, memstore.Window{Limit: 1, Offset: 2}, "ref")
	if err != nil {
		t.Fatalf("LinksPage: %v", err)
	}
	if len(links) != 1 || links[0].Label != "l3" {
		t.Errorf("LinksPage 1@2 = %+v, want the one link l3", links)
	}

	for i := 1; i < 4; i++ {
		if err := c.Supersede(ctx, chain[i-1], chain[i]); err != nil {
			t.Fatalf("Supersede: %v", err)
		}
	}
	for name, args := range map[string]struct {
		id      int64
		subject string
	}{"chain": {chain[1], ""}, "subject": {0, "windowed"}} {
		entries, err := c.HistoryPage(ctx, args.id, args.subject, memstore.Window{Limit: 2, Offset: 1})
		if err != nil {
			t.Fatalf("HistoryPage (%s): %v", name, err)
		}
		if len(entries) != 2 || entries[0].Fact.Content != "v2" || entries[0].Position != 1 || entries[1].Fact.Content != "v3" || entries[0].ChainLength != 4 {
			t.Errorf("HistoryPage (%s) 2@1 = %+v, want v2 and v3 at positions 1 and 2 of 4", name, entries)
		}
	}
	whole, err := c.History(ctx, chain[0], "")
	if err != nil || len(whole) != 4 {
		t.Errorf("History: %d entries, err %v; want 4", len(whole), err)
	}

	if _, err := c.HistoryPage(ctx, chain[0], "", memstore.Window{Offset: -1}); err == nil {
		t.Error("HistoryPage with a negative offset: want an error, got none")
	}
}

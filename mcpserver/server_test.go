package mcpserver_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"testing"

	"github.com/matthewjhunter/go-embedding"
	"github.com/matthewjhunter/memstore"
	"github.com/matthewjhunter/memstore/internal/fence"
	"github.com/matthewjhunter/memstore/internal/teststore"
	"github.com/matthewjhunter/memstore/mcpserver"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// --- test helpers ---

type mockEmbedder struct {
	dim       int
	callCount int
	err       error
}

func (m *mockEmbedder) Embed(_ context.Context, texts []string) ([][]float32, error) {
	m.callCount++
	if m.err != nil {
		return nil, m.err
	}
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

func newTestServer(t *testing.T) (*mcpserver.WriteServer, teststore.Store, *mockEmbedder) {
	t.Helper()
	return newTestServerWithConfig(t, mcpserver.Config{})
}

// newTestServerWithConfig returns a write-capable server: a *WriteServer
// embeds *MemoryServer, so it answers the read tools too and a test can call
// either half. Tests that need the retrieval-only shape build a *MemoryServer
// directly.
func newTestServerWithConfig(t *testing.T, cfg mcpserver.Config) (*mcpserver.WriteServer, teststore.Store, *mockEmbedder) {
	t.Helper()
	embedder := &mockEmbedder{dim: 4}
	store := teststore.New(t, embedder, "test")

	return mcpserver.NewWriteServerWithConfig(store, cfg), store, embedder
}

// assertRejected checks the write-tool contract for a caller-side mistake: the
// message reaches the text channel and IsError stays down, because nothing
// failed -- the arguments never described a request memstore could act on. The
// structured half of the contract (status invalid_input plus a reason) is
// covered by TestWriteToolsReportRejectionStructurally.
func assertRejected(t *testing.T, r *mcp.CallToolResult) {
	t.Helper()
	text := resultText(t, r)
	if !strings.HasPrefix(text, "Error:") {
		t.Errorf("expected a rejection message, got: %s", text)
	}
	if r.IsError {
		t.Errorf("IsError set on invalid input; a client that honours it may drop the typed result: %s", text)
	}
}

// assertStoreError is assertRejected's counterpart: memstore failing at
// something it was asked to do keeps IsError, so a client that honours the flag
// is told the result is not trustworthy.
//
// A missing id used to land here too, for want of a sentinel to test for. It no
// longer does -- memstore.ErrNotFound made that a caller mistake (#165) -- so
// what is left is a genuine failure: an outage, a broken query, a failed seal.
func assertStoreError(t *testing.T, r *mcp.CallToolResult) {
	t.Helper()
	if !r.IsError {
		t.Errorf("expected IsError on a store failure, got: %s", resultText(t, r))
	}
}

// assertInvalidInput checks the contract for a rejected argument: the message
// reaches the text channel, and IsError stays down. IsError means memstore failed
// at something it was asked to do; a call that never became a valid request is the
// caller's mistake, and flagging it costs the framing on clients that read only the
// text block when the flag is set. See TestReadToolsReportFailuresOnBothChannels.
func assertInvalidInput(t *testing.T, r *mcp.CallToolResult, want string) {
	t.Helper()
	text := resultText(t, r)
	if !strings.Contains(text, want) {
		t.Errorf("expected a message about %q, got: %s", want, text)
	}
	if r.IsError {
		t.Errorf("IsError set on invalid input; the structured framing may be dropped: %s", text)
	}
}

// resultText extracts the text from a CallToolResult's first content block.
func resultText(t *testing.T, r *mcp.CallToolResult) string {
	t.Helper()
	if r == nil {
		t.Fatal("nil result")
		return "" // SA5011: newer staticcheck misses that Fatal terminates
	}
	if len(r.Content) == 0 {
		t.Fatal("empty content")
	}
	tc, ok := r.Content[0].(*mcp.TextContent)
	if !ok {
		t.Fatalf("expected TextContent, got %T", r.Content[0])
	}
	return tc.Text
}

// insertFact is a test helper that inserts a fact with an embedding.
func insertFact(t *testing.T, store teststore.Store, embedder *mockEmbedder, content, subject, category string) int64 {
	t.Helper()
	ctx := context.Background()
	emb, err := embedding.Single(ctx, embedder, content)
	if err != nil {
		t.Fatal(err)
	}
	id, err := store.Insert(ctx, memstore.Fact{
		Content:   content,
		Subject:   subject,
		Category:  category,
		Embedding: emb,
	})
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// --- memory_store tests ---

func TestHandleStore_Basic(t *testing.T) {
	srv, _, emb := newTestServer(t)
	ctx := context.Background()

	result, _, err := srv.HandleStore(ctx, nil, mcpserver.StoreInput{
		Content: "Matthew prefers dark mode",
		Subject: "matthew",
	})
	if err != nil {
		t.Fatal(err)
	}

	text := resultText(t, result)
	if !strings.Contains(text, "Stored") {
		t.Errorf("expected success message, got: %s", text)
	}
	if !strings.Contains(text, `category="note"`) {
		t.Errorf("expected default category 'note', got: %s", text)
	}
	if result.IsError {
		t.Error("expected IsError=false")
	}
	// Embedding is the daemon's queue's job, never the MCP handler's: a fact
	// stored here waits for the next backfill drain.
	if emb.callCount != 0 {
		t.Errorf("handler embedded inline: %d embed calls, want 0", emb.callCount)
	}
}

func TestHandleStore_WithCategory(t *testing.T) {
	srv, _, _ := newTestServer(t)
	ctx := context.Background()

	result, _, err := srv.HandleStore(ctx, nil, mcpserver.StoreInput{
		Content:  "Matthew prefers dark mode",
		Subject:  "matthew",
		Category: "preference",
	})
	if err != nil {
		t.Fatal(err)
	}

	text := resultText(t, result)
	if !strings.Contains(text, `category="preference"`) {
		t.Errorf("expected category 'preference', got: %s", text)
	}
}

func TestHandleStore_WithMetadata(t *testing.T) {
	srv, store, _ := newTestServer(t)
	ctx := context.Background()

	meta := map[string]any{"source": "conversation", "confidence": "high"}
	result, _, err := srv.HandleStore(ctx, nil, mcpserver.StoreInput{
		Content:  "Matthew works at Acme Corp",
		Subject:  "matthew",
		Category: "identity",
		Metadata: meta,
	})
	if err != nil {
		t.Fatal(err)
	}
	if result.IsError {
		t.Fatalf("unexpected error: %s", resultText(t, result))
	}

	// Verify metadata persisted.
	facts, err := store.List(ctx, memstore.QueryOpts{Subject: "matthew", OnlyActive: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(facts) != 1 {
		t.Fatalf("expected 1 fact, got %d", len(facts))
	}
	if !strings.Contains(string(facts[0].Metadata), `"source"`) {
		t.Errorf("metadata missing 'source' key: got %s", facts[0].Metadata)
	}
}

func TestHandleStore_Duplicate(t *testing.T) {
	srv, _, emb := newTestServer(t)
	ctx := context.Background()

	input := mcpserver.StoreInput{
		Content: "Matthew prefers dark mode",
		Subject: "matthew",
	}

	// First insert succeeds.
	result, _, _ := srv.HandleStore(ctx, nil, input)
	if result.IsError {
		t.Fatal("first insert should succeed")
	}

	// Second insert reports duplicate.
	embedBefore := emb.callCount
	result, _, _ = srv.HandleStore(ctx, nil, input)
	text := resultText(t, result)
	if !strings.Contains(text, "duplicate") {
		t.Errorf("expected duplicate message, got: %s", text)
	}
	if result.IsError {
		t.Error("duplicate should not be an error")
	}
	// No embed call for the duplicate.
	if emb.callCount != embedBefore {
		t.Errorf("embed should not be called for duplicate, calls: %d -> %d", embedBefore, emb.callCount)
	}
}

func TestHandleStore_EmptyContent(t *testing.T) {
	srv, _, _ := newTestServer(t)
	ctx := context.Background()

	result, _, _ := srv.HandleStore(ctx, nil, mcpserver.StoreInput{
		Content: "",
		Subject: "matthew",
	})
	assertRejected(t, result)
}

func TestHandleStore_EmptySubject(t *testing.T) {
	srv, _, _ := newTestServer(t)
	ctx := context.Background()

	result, _, _ := srv.HandleStore(ctx, nil, mcpserver.StoreInput{
		Content: "Some fact",
		Subject: "",
	})
	assertRejected(t, result)
}

// --- memory_store_batch tests ---

func TestHandleStoreBatch_Basic(t *testing.T) {
	srv, store, emb := newTestServer(t)
	ctx := context.Background()

	result, _, err := srv.HandleStoreBatch(ctx, nil, mcpserver.StoreBatchInput{
		Facts: []mcpserver.StoreInput{
			{Content: "oidclient wraps go-oidc", Subject: "oidclient", Category: "project"},
			{Content: "SF uses webauth for SSO", Subject: "sf", Category: "project"},
			{Content: "Herald migrating to oidclient", Subject: "herald", Category: "project"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	text := resultText(t, result)
	if !strings.Contains(text, "3/3 stored") {
		t.Errorf("expected 3/3 stored, got: %s", text)
	}
	if result.IsError {
		t.Error("expected IsError=false")
	}
	if emb.callCount != 0 {
		t.Errorf("handler embedded inline: %d embed calls, want 0", emb.callCount)
	}

	// Verify all facts persisted.
	facts, _ := store.List(ctx, memstore.QueryOpts{OnlyActive: true})
	if len(facts) != 3 {
		t.Errorf("expected 3 facts in store, got %d", len(facts))
	}
}

func TestHandleStoreBatch_PartialFailure(t *testing.T) {
	srv, store, _ := newTestServer(t)
	ctx := context.Background()

	result, _, err := srv.HandleStoreBatch(ctx, nil, mcpserver.StoreBatchInput{
		Facts: []mcpserver.StoreInput{
			{Content: "Valid fact one", Subject: "test"},
			{Content: "", Subject: "test"},           // empty content
			{Content: "Valid fact two", Subject: ""}, // empty subject
			{Content: "Valid fact three", Subject: "test"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	text := resultText(t, result)
	if !strings.Contains(text, "2/4 stored") {
		t.Errorf("expected 2/4 stored, got: %s", text)
	}

	facts, _ := store.List(ctx, memstore.QueryOpts{OnlyActive: true})
	if len(facts) != 2 {
		t.Errorf("expected 2 facts, got %d", len(facts))
	}
}

func TestHandleStoreBatch_Dedup(t *testing.T) {
	srv, _, _ := newTestServer(t)
	ctx := context.Background()

	// Insert a fact first.
	srv.HandleStore(ctx, nil, mcpserver.StoreInput{
		Content: "Existing fact",
		Subject: "test",
	})

	// Batch with a duplicate.
	result, _, _ := srv.HandleStoreBatch(ctx, nil, mcpserver.StoreBatchInput{
		Facts: []mcpserver.StoreInput{
			{Content: "Existing fact", Subject: "test"},
			{Content: "New fact", Subject: "test"},
		},
	})

	text := resultText(t, result)
	if !strings.Contains(text, "1/2 stored") {
		t.Errorf("expected 1/2 stored (one dup), got: %s", text)
	}
	if !strings.Contains(text, "duplicate") {
		t.Errorf("expected duplicate message, got: %s", text)
	}
}

func TestHandleStoreBatch_WithSupersedes(t *testing.T) {
	srv, _, _ := newTestServer(t)
	ctx := context.Background()

	// Insert a fact to supersede.
	r, _, _ := srv.HandleStore(ctx, nil, mcpserver.StoreInput{
		Content: "Old repo list",
		Subject: "matthew",
	})
	text := resultText(t, r)
	// Extract the ID.
	if !strings.Contains(text, "id=1") {
		t.Fatalf("expected id=1, got: %s", text)
	}

	oldID := int64(1)
	result, _, _ := srv.HandleStoreBatch(ctx, nil, mcpserver.StoreBatchInput{
		Facts: []mcpserver.StoreInput{
			{Content: "Updated repo list with oidclient", Subject: "matthew", Supersedes: &oldID},
		},
	})

	text = resultText(t, result)
	if !strings.Contains(text, "1/1 stored") {
		t.Errorf("expected 1/1 stored, got: %s", text)
	}
	if !strings.Contains(text, "supersedes 1") {
		t.Errorf("expected supersedes message, got: %s", text)
	}
}

func TestHandleStoreBatch_Empty(t *testing.T) {
	srv, _, _ := newTestServer(t)
	ctx := context.Background()

	result, _, _ := srv.HandleStoreBatch(ctx, nil, mcpserver.StoreBatchInput{
		Facts: nil,
	})
	assertRejected(t, result)
}

func TestHandleStoreBatch_TooMany(t *testing.T) {
	srv, _, _ := newTestServer(t)
	ctx := context.Background()

	facts := make([]mcpserver.StoreInput, 21)
	for i := range facts {
		facts[i] = mcpserver.StoreInput{Content: fmt.Sprintf("fact %d", i), Subject: "test"}
	}

	result, _, _ := srv.HandleStoreBatch(ctx, nil, mcpserver.StoreBatchInput{Facts: facts})
	assertRejected(t, result)
}

// --- memory_search tests ---

func TestHandleSearch_Basic(t *testing.T) {
	srv, store, emb := newTestServer(t)
	ctx := context.Background()

	insertFact(t, store, emb, "Matthew prefers dark mode", "matthew", "preference")
	insertFact(t, store, emb, "Matthew uses Go for backend work", "matthew", "capability")
	insertFact(t, store, emb, "The project uses SQLite", "memstore", "project")

	result, _, err := srv.HandleSearch(ctx, nil, mcpserver.SearchInput{
		Query: "dark mode preference",
	})
	if err != nil {
		t.Fatal(err)
	}
	if result.IsError {
		t.Fatalf("unexpected error: %s", resultText(t, result))
	}

	text := resultText(t, result)
	if !strings.Contains(text, "dark mode") {
		t.Errorf("expected result containing 'dark mode', got: %s", text)
	}
}

func TestHandleSearch_WithSubjectFilter(t *testing.T) {
	srv, store, emb := newTestServer(t)
	ctx := context.Background()

	insertFact(t, store, emb, "Matthew prefers dark mode", "matthew", "preference")
	insertFact(t, store, emb, "The project uses SQLite", "memstore", "project")

	result, _, _ := srv.HandleSearch(ctx, nil, mcpserver.SearchInput{
		Query:   "preferences",
		Subject: "memstore",
	})

	text := resultText(t, result)
	if strings.Contains(text, "dark mode") {
		t.Error("subject filter should have excluded matthew's fact")
	}
}

func TestHandleSearch_NoResults(t *testing.T) {
	srv, _, _ := newTestServer(t)
	ctx := context.Background()

	result, _, _ := srv.HandleSearch(ctx, nil, mcpserver.SearchInput{
		Query: "nonexistent topic",
	})

	text := resultText(t, result)
	if !strings.Contains(text, "No matching") {
		t.Errorf("expected 'No matching' message, got: %s", text)
	}
}

func TestHandleSearch_EmptyQuery(t *testing.T) {
	srv, _, _ := newTestServer(t)
	ctx := context.Background()

	result, _, _ := srv.HandleSearch(ctx, nil, mcpserver.SearchInput{Query: ""})
	assertInvalidInput(t, result, "query is required")
}

// recordingStore wraps a Store and counts Search vs SearchFTS calls so a test
// can assert which retrieval path HandleSearch took. All other methods delegate
// to the embedded interface.
type recordingStore struct {
	memstore.Store
	searchCalls int
	ftsCalls    int
}

func (r *recordingStore) Search(ctx context.Context, q string, opts memstore.SearchOpts) ([]memstore.SearchResult, error) {
	r.searchCalls++
	return r.Store.Search(ctx, q, opts)
}

func (r *recordingStore) SearchFTS(ctx context.Context, q string, opts memstore.SearchOpts) ([]memstore.SearchResult, error) {
	r.ftsCalls++
	return r.Store.SearchFTS(ctx, q, opts)
}

// TestHandleSearch_NilServerEmbedder_StoreEmbeds_UsesHybrid guards the
// daemon/remote-mode bug: the MCP process has no local embedder (ms.embedder ==
// nil) but the backing store embeds the query itself (locally for
// SQLite/Postgres, server-side for the remote daemon). HandleSearch must route
// to hybrid Search, not silently drop to FTS-only and lose vector recall.
func TestHandleSearch_NilServerEmbedder_StoreEmbeds_UsesHybrid(t *testing.T) {
	_, store, emb := newTestServer(t)
	ctx := context.Background()

	insertFact(t, store, emb, "Matthew prefers dark mode", "matthew", "preference")
	insertFact(t, store, emb, "The project uses SQLite for storage", "memstore", "project")

	rec := &recordingStore{Store: store}
	// nil server embedder mirrors daemon/remote mode; rec (backed by a store
	// that embeds) stands in for the daemon that does hybrid search.
	srv := mcpserver.NewWriteServer(rec)

	result, _, err := srv.HandleSearch(ctx, nil, mcpserver.SearchInput{Query: "dark mode"})
	if err != nil {
		t.Fatal(err)
	}
	if result.IsError {
		t.Fatalf("unexpected error: %s", resultText(t, result))
	}
	if rec.searchCalls != 1 {
		t.Errorf("expected hybrid Search to be called once, got %d (FTS calls: %d)", rec.searchCalls, rec.ftsCalls)
	}
	if rec.ftsCalls != 0 {
		t.Errorf("expected no FTS-only fallback when the store can embed, got %d FTS calls", rec.ftsCalls)
	}
}

// TestHandleSearch_NoEmbeddings_FallsBackToFTS covers `memstore-mcp
// --no-embeddings`: a local store built with no embedder. Its Search errors, so
// HandleSearch must fall back to FTS-only and still return results.
func TestHandleSearch_NoEmbeddings_FallsBackToFTS(t *testing.T) {
	ctx := context.Background()
	// No embedder on the store: hybrid Search will error and force the fallback.
	store := teststore.New(t, nil, "test")
	if _, err := store.Insert(ctx, memstore.Fact{Content: "Matthew prefers dark mode", Subject: "matthew", Category: "preference"}); err != nil {
		t.Fatal(err)
	}

	rec := &recordingStore{Store: store}
	srv := mcpserver.NewWriteServer(rec)

	result, _, err := srv.HandleSearch(ctx, nil, mcpserver.SearchInput{Query: "dark mode"})
	if err != nil {
		t.Fatal(err)
	}
	if result.IsError {
		t.Fatalf("expected FTS fallback to succeed, got error: %s", resultText(t, result))
	}
	if rec.searchCalls != 1 || rec.ftsCalls != 1 {
		t.Errorf("expected Search tried then FTS fallback (1/1), got search=%d fts=%d", rec.searchCalls, rec.ftsCalls)
	}
	if text := resultText(t, result); !strings.Contains(text, "dark mode") {
		t.Errorf("expected FTS result containing 'dark mode', got: %s", text)
	}
}

// --- memory_list tests ---

func TestHandleList_Basic(t *testing.T) {
	srv, store, emb := newTestServer(t)
	ctx := context.Background()

	insertFact(t, store, emb, "Matthew prefers dark mode", "matthew", "preference")
	insertFact(t, store, emb, "Matthew uses Go", "matthew", "capability")

	result, _, err := srv.HandleList(ctx, nil, mcpserver.ListInput{})
	if err != nil {
		t.Fatal(err)
	}

	text := resultText(t, result)
	if !strings.Contains(text, "dark mode") {
		t.Error("expected list to contain 'dark mode'")
	}
	if !strings.Contains(text, "uses Go") {
		t.Error("expected list to contain 'uses Go'")
	}
	if !strings.Contains(text, "2 memories listed") {
		t.Errorf("expected '2 memories listed', got: %s", text)
	}
}

func TestHandleList_WithFilters(t *testing.T) {
	srv, store, emb := newTestServer(t)
	ctx := context.Background()

	insertFact(t, store, emb, "Matthew prefers dark mode", "matthew", "preference")
	insertFact(t, store, emb, "Matthew uses Go", "matthew", "capability")
	insertFact(t, store, emb, "memstore uses SQLite", "memstore", "project")

	// Filter by subject.
	result, _, _ := srv.HandleList(ctx, nil, mcpserver.ListInput{Subject: "memstore"})
	text := resultText(t, result)
	if !strings.Contains(text, "1 memories listed") {
		t.Errorf("expected 1 result for subject=memstore, got: %s", text)
	}

	// Filter by category.
	result, _, _ = srv.HandleList(ctx, nil, mcpserver.ListInput{Category: "preference"})
	text = resultText(t, result)
	if !strings.Contains(text, "1 memories listed") {
		t.Errorf("expected 1 result for category=preference, got: %s", text)
	}
}

func TestHandleList_Empty(t *testing.T) {
	srv, _, _ := newTestServer(t)
	ctx := context.Background()

	result, _, _ := srv.HandleList(ctx, nil, mcpserver.ListInput{})
	text := resultText(t, result)
	if !strings.Contains(text, "No memories") {
		t.Errorf("expected 'No memories', got: %s", text)
	}
}

// --- memory_delete tests ---

func TestHandleDelete_Basic(t *testing.T) {
	srv, store, emb := newTestServer(t)
	ctx := context.Background()

	id := insertFact(t, store, emb, "Old fact to delete", "test", "note")

	result, _, err := srv.HandleDelete(ctx, nil, mcpserver.DeleteInput{ID: id})
	if err != nil {
		t.Fatal(err)
	}
	if result.IsError {
		t.Fatalf("unexpected error: %s", resultText(t, result))
	}

	text := resultText(t, result)
	if !strings.Contains(text, "Deleted") {
		t.Errorf("expected 'Deleted' message, got: %s", text)
	}

	// Verify it's gone.
	count, _ := store.ActiveCount(ctx)
	if count != 0 {
		t.Errorf("expected 0 facts after delete, got %d", count)
	}
}

// A delete the store refuses because the fact superseded another is the
// caller's to fix, so it is reported as a rejected write with the reason, not
// as a tool failure.
func TestHandleDelete_SupersedingFactIsRejected(t *testing.T) {
	srv, store, emb := newTestServer(t)
	ctx := context.Background()

	oldID := insertFact(t, store, emb, "first version", "chain", "note")
	newID := insertFact(t, store, emb, "second version", "chain", "note")
	if err := store.Supersede(ctx, oldID, newID); err != nil {
		t.Fatal(err)
	}

	result, out, err := srv.HandleDelete(ctx, nil, mcpserver.DeleteInput{ID: newID})
	if err != nil {
		t.Fatal(err)
	}
	if result.IsError {
		t.Errorf("a refused delete was reported as a tool failure: %s", resultText(t, result))
	}
	if out.Status == "deleted" {
		t.Errorf("status = %q for a delete that did not happen", out.Status)
	}
	text := resultText(t, result)
	if want := fmt.Sprintf("fact %d", oldID); !strings.Contains(text, want) {
		t.Errorf("message %q does not name the superseded %s", text, want)
	}
}

func TestHandleDelete_InvalidID(t *testing.T) {
	srv, _, _ := newTestServer(t)
	ctx := context.Background()

	result, _, _ := srv.HandleDelete(ctx, nil, mcpserver.DeleteInput{ID: 0})
	assertRejected(t, result)
}

// TestMissingIDIsInvalidInput covers #165: naming a fact or link that does not
// exist is a caller mistake, not memstore failing at something it was asked to
// do. Before the ErrNotFound sentinel these handlers could not tell the two apart
// and took the pessimistic branch, so a bad id set IsError and a client that
// honours it dropped the typed result.
func TestMissingIDIsInvalidInput(t *testing.T) {
	srv, store, emb := newTestServer(t)
	ctx := context.Background()

	realID := insertFact(t, store, emb, "anchor fact", "anchor", "note")
	const missing = int64(999999)

	cases := []struct {
		name string
		call func() (*mcp.CallToolResult, error)
	}{
		{"delete", func() (*mcp.CallToolResult, error) {
			r, _, err := srv.HandleDelete(ctx, nil, mcpserver.DeleteInput{ID: missing})
			return r, err
		}},
		{"confirm", func() (*mcp.CallToolResult, error) {
			r, _, err := srv.HandleConfirm(ctx, nil, mcpserver.ConfirmInput{ID: missing})
			return r, err
		}},
		{"update", func() (*mcp.CallToolResult, error) {
			r, _, err := srv.HandleUpdate(ctx, nil, mcpserver.UpdateInput{ID: missing, Metadata: map[string]any{"k": "v"}})
			return r, err
		}},
		{"unlink", func() (*mcp.CallToolResult, error) {
			r, _, err := srv.HandleUnlink(ctx, nil, mcpserver.UnlinkInput{LinkID: missing})
			return r, err
		}},
		{"update_link", func() (*mcp.CallToolResult, error) {
			r, _, err := srv.HandleUpdateLink(ctx, nil, mcpserver.UpdateLinkInput{LinkID: missing, Label: "x"})
			return r, err
		}},
		{"link", func() (*mcp.CallToolResult, error) {
			r, _, err := srv.HandleLink(ctx, nil, mcpserver.LinkInput{SourceID: missing, TargetID: realID})
			return r, err
		}},
		// history is a read rather than a mutation, but it is id-targeted, so a
		// typo in the id lands the caller in the same place (#172).
		{"history", func() (*mcp.CallToolResult, error) {
			r, _, err := srv.HandleHistory(ctx, nil, mcpserver.HistoryInput{ID: missing})
			return r, err
		}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res, err := tc.call()
			if err != nil {
				t.Fatal(err)
			}
			assertRejected(t, res)
		})
	}
}

// TestMissingIDStoreFailureKeepsIsError is the other half of #165: the six
// handlers must not classify every error as a caller mistake. A real outage on
// the same call still has to set IsError, or the sentinel would have traded one
// misreport for its mirror image.
func TestMissingIDStoreFailureKeepsIsError(t *testing.T) {
	ctx := context.Background()

	embedder := &mockEmbedder{dim: 4}
	store := teststore.New(t, embedder, "test")

	// A backend gone from under a live server: the id is well-formed and the
	// failure is the store's, which is exactly the case that must keep the flag.
	srv := mcpserver.NewWriteServer(&brokenStore{Store: store})

	res, _, err := srv.HandleDelete(ctx, nil, mcpserver.DeleteInput{ID: 1})
	if err != nil {
		t.Fatal(err)
	}
	assertStoreError(t, res)

	// History reads the same closed database. Its miss branch tests a sentinel
	// rather than the presence of an error, so a query that fails outright must
	// still reach the caller flagged (#172).
	hist, _, err := srv.HandleHistory(ctx, nil, mcpserver.HistoryInput{ID: 1})
	if err != nil {
		t.Fatal(err)
	}
	assertStoreError(t, hist)
}

// TestSearchEmptyNamesTheFloor covers the observability half of #163: an empty
// result set has two very different causes, and the reader cannot act on the
// right one unless the framing says which it was.
func TestSearchEmptyNamesTheFloor(t *testing.T) {
	srv, store, emb := newTestServer(t)
	ctx := context.Background()
	insertFact(t, store, emb, "Matthew prefers dark mode", "matthew", "preference")

	// No floor: the bare message, with nothing to explain away.
	zero := 0.0
	_, env, err := srv.HandleSearch(ctx, nil, mcpserver.SearchInput{
		Query: "zzzz-no-such-content", Subject: "no-such-subject", Threshold: &zero,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(env.Framing, "No matching memories found.") {
		t.Errorf("framing = %q, want the empty-result notice", env.Framing)
	}
	if strings.Contains(env.Framing, "relevance floor") {
		t.Errorf("framing mentions a floor when none is set: %q", env.Framing)
	}

	// Floor in force: the message has to say so, and name the value.
	floor := 0.5
	_, env, err = srv.HandleSearch(ctx, nil, mcpserver.SearchInput{
		Query: "zzzz-no-such-content", Subject: "no-such-subject", Threshold: &floor,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(env.Framing, "relevance floor of 0.500") {
		t.Errorf("framing = %q, want it to name the floor", env.Framing)
	}
}

// TestSearchReportsWhatTheFloorDropped is the non-empty half of #170. The empty
// case already names the floor; a search that returns six results after the
// floor removed four otherwise looks exactly like one that only ever had six.
func TestSearchReportsWhatTheFloorDropped(t *testing.T) {
	srv, store, emb := newTestServer(t)
	ctx := context.Background()
	for _, c := range []string{"widget retries use exponential backoff", "widget has a friendly mascot"} {
		insertFact(t, store, emb, c, "widget", "decision")
	}
	store.SetReranker(&scoringReranker{score: func(doc string) float64 {
		if strings.Contains(doc, "backoff") {
			return 0.9
		}
		return 0.01
	}})

	floor := 0.05
	res, env, err := srv.HandleSearch(ctx, nil, mcpserver.SearchInput{
		Query: "widget", RerankMode: "dominant", Threshold: &floor,
	})
	if err != nil {
		t.Fatal(err)
	}

	if text := resultText(t, res); !strings.Contains(text, "dropped below the relevance floor") {
		t.Errorf("text channel does not report the drop:\n%s", text)
	}

	out := searchResultFromEnvelope(t, env)
	if out.FloorDropped != 1 {
		t.Errorf("FloorDropped = %d, want 1", out.FloorDropped)
	}
	if out.FloorTopDropped != 0.01 {
		t.Errorf("FloorTopDropped = %v, want 0.01", out.FloorTopDropped)
	}

	// A search the floor did not touch must not claim otherwise, on either channel.
	high := 0.001
	res, env, err = srv.HandleSearch(ctx, nil, mcpserver.SearchInput{
		Query: "widget", RerankMode: "dominant", Threshold: &high,
	})
	if err != nil {
		t.Fatal(err)
	}
	if text := resultText(t, res); strings.Contains(text, "dropped below") {
		t.Errorf("text channel reports a drop that did not happen:\n%s", text)
	}
	out = searchResultFromEnvelope(t, env)
	if out.FloorDropped != 0 {
		t.Errorf("FloorDropped = %d, want 0", out.FloorDropped)
	}
}

// TestGetContextReportsWhatTheFloorDropped extends #170 to the tool that needs
// it most (#173). memory_get_context runs the same floor as search over its
// relevant-context section, but said nothing about it -- and its caller is by
// definition one who does not know what to look for, so it is the least able to
// notice that anything was withheld.
func TestGetContextReportsWhatTheFloorDropped(t *testing.T) {
	srv, store, emb := newTestServer(t)
	ctx := context.Background()
	for _, c := range []string{"widget retries use exponential backoff", "widget has a friendly mascot"} {
		insertFact(t, store, emb, c, "widget", "decision")
	}
	store.SetReranker(&scoringReranker{score: func(doc string) float64 {
		if strings.Contains(doc, "backoff") {
			return 0.9
		}
		return 0.01
	}})

	floor := 0.05
	res, env, err := srv.HandleGetContext(ctx, nil, mcpserver.GetContextInput{
		Task: "widget", RerankMode: "dominant", Threshold: &floor,
	})
	if err != nil {
		t.Fatal(err)
	}

	if text := resultText(t, res); !strings.Contains(text, "dropped below the relevance floor") {
		t.Errorf("text channel does not report the drop:\n%s", text)
	}

	out := getContextResultFromEnvelope(t, env)
	if out.FloorDropped != 1 {
		t.Errorf("FloorDropped = %d, want 1", out.FloorDropped)
	}
	if out.FloorTopDropped != 0.01 {
		t.Errorf("FloorTopDropped = %v, want 0.01", out.FloorTopDropped)
	}

	// A call the floor did not touch must not claim otherwise, on either channel.
	low := 0.001
	res, env, err = srv.HandleGetContext(ctx, nil, mcpserver.GetContextInput{
		Task: "widget", RerankMode: "dominant", Threshold: &low,
	})
	if err != nil {
		t.Fatal(err)
	}
	if text := resultText(t, res); strings.Contains(text, "dropped below") {
		t.Errorf("text channel reports a drop that did not happen:\n%s", text)
	}
	if out := getContextResultFromEnvelope(t, env); out.FloorDropped != 0 {
		t.Errorf("FloorDropped = %d, want 0", out.FloorDropped)
	}
}

// --- memory_status tests ---

func TestHandleStatus_Empty(t *testing.T) {
	srv, _, _ := newTestServer(t)
	ctx := context.Background()

	result, _, err := srv.HandleStatus(ctx, nil, mcpserver.StatusInput{})
	if err != nil {
		t.Fatal(err)
	}

	text := resultText(t, result)
	if !strings.Contains(text, "Active memories: 0") {
		t.Errorf("expected 'Active memories: 0', got: %s", text)
	}
}

func TestHandleStatus_WithFacts(t *testing.T) {
	srv, store, emb := newTestServer(t)
	ctx := context.Background()

	insertFact(t, store, emb, "Matthew prefers dark mode", "matthew", "preference")
	insertFact(t, store, emb, "Matthew uses Go", "matthew", "capability")
	insertFact(t, store, emb, "memstore uses SQLite", "memstore", "project")

	result, _, _ := srv.HandleStatus(ctx, nil, mcpserver.StatusInput{})
	text := resultText(t, result)

	if !strings.Contains(text, "Active memories: 3") {
		t.Errorf("expected 'Active memories: 3', got: %s", text)
	}
	if !strings.Contains(text, "preference:") {
		t.Errorf("expected category breakdown, got: %s", text)
	}
	// Semantic subjects should appear under "Semantic" heading.
	if !strings.Contains(text, "matthew: ") {
		t.Errorf("expected subject breakdown, got: %s", text)
	}
}

// TestHandleStatus_StructuredSubjectsAreCapped covers #150: the text rendering
// capped subjects at statusMaxSubjects while the structured channel shipped the
// whole map, so a real corpus (2,560 subjects) serialized past the MCP result
// cap and the entire call got spilled to a file.
func TestHandleStatus_StructuredSubjectsAreCapped(t *testing.T) {
	srv, store, emb := newTestServer(t)
	ctx := context.Background()

	// One fact per subject, with descending counts so the ordering is
	// deterministic and the top-N is a known set.
	const subjectCount = 25
	for i := range subjectCount {
		subject := fmt.Sprintf("subject-%02d", i)
		for j := 0; j <= subjectCount-i; j++ {
			insertFact(t, store, emb, fmt.Sprintf("fact %d for %s", j, subject), subject, "note")
		}
	}

	_, out, err := srv.HandleStatus(ctx, nil, mcpserver.StatusInput{})
	if err != nil {
		t.Fatal(err)
	}

	if len(out.Subjects) != 20 {
		t.Errorf("Subjects length = %d, want 20 (the cap)", len(out.Subjects))
	}
	if out.SubjectCount != subjectCount {
		t.Errorf("SubjectCount = %d, want %d", out.SubjectCount, subjectCount)
	}
	if !out.SubjectsTruncated {
		t.Error("SubjectsTruncated = false, want true when subjects exceed the cap")
	}

	// The cap must keep the highest-count subjects, not an arbitrary 20.
	if _, ok := out.Subjects["subject-00"]; !ok {
		t.Error("expected the highest-count subject to survive the cap")
	}
	if _, ok := out.Subjects["subject-24"]; ok {
		t.Error("expected the lowest-count subject to be dropped by the cap")
	}
}

// TestHandleStatus_StructuredSubjectsUnderCap keeps the untruncated case honest:
// below the cap nothing is dropped and the truncation flag stays off.
func TestHandleStatus_StructuredSubjectsUnderCap(t *testing.T) {
	srv, store, emb := newTestServer(t)
	ctx := context.Background()

	insertFact(t, store, emb, "Matthew prefers dark mode", "matthew", "preference")
	insertFact(t, store, emb, "memstore uses SQLite", "memstore", "project")

	_, out, err := srv.HandleStatus(ctx, nil, mcpserver.StatusInput{})
	if err != nil {
		t.Fatal(err)
	}

	if len(out.Subjects) != 2 {
		t.Errorf("Subjects length = %d, want 2", len(out.Subjects))
	}
	if out.SubjectCount != 2 {
		t.Errorf("SubjectCount = %d, want 2", out.SubjectCount)
	}
	if out.SubjectsTruncated {
		t.Error("SubjectsTruncated = true, want false when subjects fit under the cap")
	}
}

// --- memory_supersede tests ---

func TestHandleSupersede_Basic(t *testing.T) {
	srv, store, emb := newTestServer(t)
	ctx := context.Background()

	oldID := insertFact(t, store, emb, "Matthew uses vim", "matthew", "preference")
	newID := insertFact(t, store, emb, "Matthew uses neovim", "matthew", "preference")

	result, _, err := srv.HandleSupersede(ctx, nil, mcpserver.SupersedeInput{OldID: oldID, NewID: newID})
	if err != nil {
		t.Fatal(err)
	}
	if result.IsError {
		t.Fatalf("unexpected error: %s", resultText(t, result))
	}
	text := resultText(t, result)
	if !strings.Contains(text, "Superseded") {
		t.Errorf("expected 'Superseded', got: %s", text)
	}

	// Verify old fact is superseded.
	old, _ := store.Get(ctx, oldID)
	if old.SupersededBy == nil {
		t.Error("old fact should be superseded")
	}
}

func TestHandleSupersede_AlreadySuperseded(t *testing.T) {
	srv, store, emb := newTestServer(t)
	ctx := context.Background()

	id1 := insertFact(t, store, emb, "v1", "X", "test")
	id2 := insertFact(t, store, emb, "v2", "X", "test")
	id3 := insertFact(t, store, emb, "v3", "X", "test")

	store.Supersede(ctx, id1, id2)

	result, _, _ := srv.HandleSupersede(ctx, nil, mcpserver.SupersedeInput{OldID: id1, NewID: id3})
	assertRejected(t, result)
	text := resultText(t, result)
	if !strings.Contains(text, "already superseded") {
		t.Errorf("expected 'already superseded' message, got: %s", text)
	}
}

func TestHandleSupersede_NotFound(t *testing.T) {
	srv, store, emb := newTestServer(t)
	ctx := context.Background()

	id := insertFact(t, store, emb, "exists", "X", "test")

	result, _, _ := srv.HandleSupersede(ctx, nil, mcpserver.SupersedeInput{OldID: 99999, NewID: id})
	assertRejected(t, result)

	result, _, _ = srv.HandleSupersede(ctx, nil, mcpserver.SupersedeInput{OldID: id, NewID: 99999})
	assertRejected(t, result)
}

func TestHandleSupersede_SameID(t *testing.T) {
	srv, _, _ := newTestServer(t)
	ctx := context.Background()

	result, _, _ := srv.HandleSupersede(ctx, nil, mcpserver.SupersedeInput{OldID: 1, NewID: 1})
	assertRejected(t, result)
}

func TestHandleSupersede_InvalidIDs(t *testing.T) {
	srv, _, _ := newTestServer(t)
	ctx := context.Background()

	result, _, _ := srv.HandleSupersede(ctx, nil, mcpserver.SupersedeInput{OldID: 0, NewID: 1})
	assertRejected(t, result)

	result, _, _ = srv.HandleSupersede(ctx, nil, mcpserver.SupersedeInput{OldID: 1, NewID: -1})
	assertRejected(t, result)
}

// --- memory_store with supersedes ---

func TestHandleStore_WithSupersedes(t *testing.T) {
	srv, store, emb := newTestServer(t)
	ctx := context.Background()

	oldID := insertFact(t, store, emb, "Matthew uses vim", "matthew", "preference")

	result, _, err := srv.HandleStore(ctx, nil, mcpserver.StoreInput{
		Content:    "Matthew uses neovim",
		Subject:    "matthew",
		Category:   "preference",
		Supersedes: &oldID,
	})
	if err != nil {
		t.Fatal(err)
	}
	if result.IsError {
		t.Fatalf("unexpected error: %s", resultText(t, result))
	}

	text := resultText(t, result)
	if !strings.Contains(text, "Superseded") {
		t.Errorf("expected supersession confirmation, got: %s", text)
	}

	// Verify old fact is superseded.
	old, _ := store.Get(ctx, oldID)
	if old.SupersededBy == nil {
		t.Error("old fact should be superseded")
	}
}

func TestHandleStore_WithSupersedes_InvalidOldID(t *testing.T) {
	srv, _, _ := newTestServer(t)
	ctx := context.Background()

	badID := int64(99999)
	result, _, err := srv.HandleStore(ctx, nil, mcpserver.StoreInput{
		Content:    "Matthew uses neovim",
		Subject:    "matthew",
		Category:   "preference",
		Supersedes: &badID,
	})
	if err != nil {
		t.Fatal(err)
	}
	// The fact should still be stored even if supersession fails.
	text := resultText(t, result)
	if !strings.Contains(text, "Stored") {
		t.Errorf("expected fact to be stored despite supersession failure, got: %s", text)
	}
	if !strings.Contains(text, "Warning") {
		t.Errorf("expected warning about failed supersession, got: %s", text)
	}
	if result.IsError {
		t.Error("should not be an error -- fact was stored successfully")
	}
}

// --- memory_search with include_superseded ---

func TestHandleSearch_AutoTouch(t *testing.T) {
	srv, store, emb := newTestServer(t)
	ctx := context.Background()

	id := insertFact(t, store, emb, "Matthew prefers dark mode", "matthew", "preference")

	// Verify initial use_count is 0.
	before, _ := store.Get(ctx, id)
	if before.UseCount != 0 {
		t.Fatalf("initial use_count = %d, want 0", before.UseCount)
	}

	// Search should auto-touch.
	result, _, _ := srv.HandleSearch(ctx, nil, mcpserver.SearchInput{Query: "dark mode"})
	text := resultText(t, result)
	if !strings.Contains(text, "used=1") {
		t.Errorf("expected used=1 in output, got: %s", text)
	}

	// Verify use_count was bumped in the store.
	after, _ := store.Get(ctx, id)
	if after.UseCount != 1 {
		t.Errorf("use_count after search = %d, want 1", after.UseCount)
	}
}

func TestHandleSearch_IncludeSuperseded(t *testing.T) {
	srv, store, emb := newTestServer(t)
	ctx := context.Background()

	oldID := insertFact(t, store, emb, "Matthew uses vim editor", "matthew", "preference")
	newID := insertFact(t, store, emb, "Matthew uses neovim editor", "matthew", "preference")
	store.Supersede(ctx, oldID, newID)

	// Without include_superseded: only active fact.
	result, _, _ := srv.HandleSearch(ctx, nil, mcpserver.SearchInput{
		Query: "editor",
	})
	text := resultText(t, result)
	if strings.Contains(text, "SUPERSEDED") {
		t.Error("should not show superseded tag when include_superseded=false")
	}

	// With include_superseded: both facts, superseded one tagged.
	result, _, _ = srv.HandleSearch(ctx, nil, mcpserver.SearchInput{
		Query:             "editor",
		IncludeSuperseded: true,
	})
	text = resultText(t, result)
	if !strings.Contains(text, "SUPERSEDED") {
		t.Errorf("expected [SUPERSEDED] tag, got: %s", text)
	}
	if !strings.Contains(text, "vim") {
		t.Errorf("expected superseded fact in results, got: %s", text)
	}
}

// --- memory_history tests ---

func TestHandleHistory_ByID(t *testing.T) {
	srv, store, emb := newTestServer(t)
	ctx := context.Background()

	id1 := insertFact(t, store, emb, "v1", "X", "test")
	id2 := insertFact(t, store, emb, "v2", "X", "test")
	id3 := insertFact(t, store, emb, "v3", "X", "test")

	store.Supersede(ctx, id1, id2)
	store.Supersede(ctx, id2, id3)

	result, _, err := srv.HandleHistory(ctx, nil, mcpserver.HistoryInput{ID: id2})
	if err != nil {
		t.Fatal(err)
	}
	if result.IsError {
		t.Fatalf("unexpected error: %s", resultText(t, result))
	}
	text := resultText(t, result)
	if !strings.Contains(text, "v1") || !strings.Contains(text, "v2") || !strings.Contains(text, "v3") {
		t.Errorf("expected all chain entries, got: %s", text)
	}
	if !strings.Contains(text, "SUPERSEDED") {
		t.Errorf("expected SUPERSEDED status, got: %s", text)
	}
	if !strings.Contains(text, "ACTIVE") {
		t.Errorf("expected ACTIVE status for latest fact, got: %s", text)
	}
}

func TestHandleHistory_BySubject(t *testing.T) {
	srv, store, emb := newTestServer(t)
	ctx := context.Background()

	insertFact(t, store, emb, "fact A", "matthew", "test")
	insertFact(t, store, emb, "fact B", "matthew", "test")
	insertFact(t, store, emb, "other fact", "memstore", "test")

	result, _, err := srv.HandleHistory(ctx, nil, mcpserver.HistoryInput{Subject: "matthew"})
	if err != nil {
		t.Fatal(err)
	}
	text := resultText(t, result)
	if !strings.Contains(text, "fact A") || !strings.Contains(text, "fact B") {
		t.Errorf("expected both matthew facts, got: %s", text)
	}
	if strings.Contains(text, "other fact") {
		t.Error("should not include facts from other subjects")
	}
}

func TestHandleHistory_NeitherIDNorSubject(t *testing.T) {
	srv, _, _ := newTestServer(t)
	result, _, _ := srv.HandleHistory(context.Background(), nil, mcpserver.HistoryInput{})
	assertInvalidInput(t, result, "provide either id or subject")
}

func TestHandleHistory_Empty(t *testing.T) {
	srv, _, _ := newTestServer(t)
	result, _, _ := srv.HandleHistory(context.Background(), nil, mcpserver.HistoryInput{Subject: "nobody"})
	text := resultText(t, result)
	if !strings.Contains(text, "No history") {
		t.Errorf("expected 'No history' message, got: %s", text)
	}
}

// --- memory_confirm tests ---

func TestHandleConfirm_Basic(t *testing.T) {
	srv, store, emb := newTestServer(t)
	ctx := context.Background()

	id := insertFact(t, store, emb, "Matthew prefers dark mode", "matthew", "preference")

	result, _, err := srv.HandleConfirm(ctx, nil, mcpserver.ConfirmInput{ID: id})
	if err != nil {
		t.Fatal(err)
	}
	if result.IsError {
		t.Fatalf("unexpected error: %s", resultText(t, result))
	}
	text := resultText(t, result)
	if !strings.Contains(text, "Confirmed") {
		t.Errorf("expected 'Confirmed', got: %s", text)
	}
	if !strings.Contains(text, "count=1") {
		t.Errorf("expected count=1, got: %s", text)
	}

	// Second confirm.
	result, _, _ = srv.HandleConfirm(ctx, nil, mcpserver.ConfirmInput{ID: id})
	text = resultText(t, result)
	if !strings.Contains(text, "count=2") {
		t.Errorf("expected count=2, got: %s", text)
	}
}

func TestHandleConfirm_InvalidID(t *testing.T) {
	srv, _, _ := newTestServer(t)
	result, _, _ := srv.HandleConfirm(context.Background(), nil, mcpserver.ConfirmInput{ID: 0})
	assertRejected(t, result)
}

// --- metadata filter tests ---

func TestHandleSearch_MetadataFilter(t *testing.T) {
	srv, store, emb := newTestServer(t)
	ctx := context.Background()

	// Insert two facts with different metadata.
	embVec, _ := embedding.Single(ctx, emb, "fact with source")
	store.Insert(ctx, memstore.Fact{
		Content:   "Matthew prefers dark mode",
		Subject:   "matthew",
		Category:  "preference",
		Embedding: embVec,
		Metadata:  []byte(`{"source":"conversation"}`),
	})
	embVec2, _ := embedding.Single(ctx, emb, "fact without source")
	store.Insert(ctx, memstore.Fact{
		Content:   "Matthew prefers light mode",
		Subject:   "matthew",
		Category:  "preference",
		Embedding: embVec2,
		Metadata:  []byte(`{"source":"import"}`),
	})

	// Filter by source=conversation.
	result, _, err := srv.HandleSearch(ctx, nil, mcpserver.SearchInput{
		Query:    "mode preference",
		Metadata: map[string]any{"source": "conversation"},
	})
	if err != nil {
		t.Fatal(err)
	}
	text := resultText(t, result)
	if !strings.Contains(text, "dark mode") {
		t.Errorf("expected dark mode fact, got: %s", text)
	}
	if strings.Contains(text, "light mode") {
		t.Errorf("should not include light mode fact (wrong source), got: %s", text)
	}
}

// --- memory_update tests ---

func TestHandleUpdate_Basic(t *testing.T) {
	srv, store, emb := newTestServer(t)
	ctx := context.Background()

	id := insertFact(t, store, emb, "test fact", "X", "note")

	result, _, err := srv.HandleUpdate(ctx, nil, mcpserver.UpdateInput{
		ID:       id,
		Metadata: map[string]any{"status": "completed"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if result.IsError {
		t.Fatalf("unexpected error: %s", resultText(t, result))
	}
	text := resultText(t, result)
	if !strings.Contains(text, "Updated") {
		t.Errorf("expected 'Updated', got: %s", text)
	}

	// Verify metadata was patched.
	got, _ := store.Get(ctx, id)
	if !strings.Contains(string(got.Metadata), `"status"`) {
		t.Errorf("metadata not updated: %s", got.Metadata)
	}
}

func TestHandleUpdate_EmptyMetadata(t *testing.T) {
	srv, _, _ := newTestServer(t)
	result, _, _ := srv.HandleUpdate(context.Background(), nil, mcpserver.UpdateInput{
		ID:       1,
		Metadata: map[string]any{},
	})
	assertRejected(t, result)
}

func TestHandleUpdate_InvalidID(t *testing.T) {
	srv, _, _ := newTestServer(t)

	for _, id := range []int64{0, -1} {
		result, _, _ := srv.HandleUpdate(context.Background(), nil, mcpserver.UpdateInput{
			ID:       id,
			Metadata: map[string]any{"key": "val"},
		})
		assertRejected(t, result)
	}
}

// --- memory_task_create tests ---

func TestHandleTaskCreate_Basic(t *testing.T) {
	srv, store, _ := newTestServer(t)
	ctx := context.Background()

	result, _, err := srv.HandleTaskCreate(ctx, nil, mcpserver.TaskCreateInput{
		Content: "Fix the login bug",
		Scope:   "matthew",
	})
	if err != nil {
		t.Fatal(err)
	}
	if result.IsError {
		t.Fatalf("unexpected error: %s", resultText(t, result))
	}
	text := resultText(t, result)
	if !strings.Contains(text, "Created task") {
		t.Errorf("expected 'Created task', got: %s", text)
	}

	// Verify metadata schema.
	facts, _ := store.List(ctx, memstore.QueryOpts{Subject: "todo", OnlyActive: true})
	if len(facts) != 1 {
		t.Fatalf("expected 1 task, got %d", len(facts))
	}
	meta := metaMap(t, facts[0].Metadata)
	for key, want := range map[string]string{"kind": "task", "scope": "matthew", "status": "pending", "priority": "normal", "surface": "startup"} {
		if meta[key] != want {
			t.Errorf("metadata[%s] = %v, want %q: %s", key, meta[key], want, facts[0].Metadata)
		}
	}
}

func TestHandleTaskCreate_Defaults(t *testing.T) {
	srv, store, _ := newTestServer(t)
	ctx := context.Background()

	result, _, _ := srv.HandleTaskCreate(ctx, nil, mcpserver.TaskCreateInput{
		Content: "Default priority task",
		Scope:   "claude",
	})
	if result.IsError {
		t.Fatalf("unexpected error: %s", resultText(t, result))
	}

	facts, _ := store.List(ctx, memstore.QueryOpts{Subject: "todo", OnlyActive: true})
	if len(facts) != 1 {
		t.Fatalf("expected 1 task, got %d", len(facts))
	}
	meta := metaMap(t, facts[0].Metadata)
	if meta["priority"] != "normal" {
		t.Errorf("expected default priority=normal: %s", meta)
	}
	if facts[0].Category != "note" {
		t.Errorf("expected category=note, got %s", facts[0].Category)
	}
}

func TestHandleTaskCreate_InvalidScope(t *testing.T) {
	srv, _, _ := newTestServer(t)
	result, _, _ := srv.HandleTaskCreate(context.Background(), nil, mcpserver.TaskCreateInput{
		Content: "Bad scope",
		Scope:   "invalid",
	})
	assertRejected(t, result)
}

func TestHandleTaskCreate_InvalidPriority(t *testing.T) {
	srv, _, _ := newTestServer(t)
	result, _, _ := srv.HandleTaskCreate(context.Background(), nil, mcpserver.TaskCreateInput{
		Content:  "Bad priority",
		Scope:    "matthew",
		Priority: "urgent",
	})
	assertRejected(t, result)
}

// --- memory_task_update tests ---

func TestHandleTaskUpdate_Complete(t *testing.T) {
	srv, store, _ := newTestServer(t)
	ctx := context.Background()

	// Create a task first.
	srv.HandleTaskCreate(ctx, nil, mcpserver.TaskCreateInput{
		Content: "Task to complete",
		Scope:   "matthew",
	})
	facts, _ := store.List(ctx, memstore.QueryOpts{Subject: "todo", OnlyActive: true})
	taskID := facts[0].ID

	result, _, err := srv.HandleTaskUpdate(ctx, nil, mcpserver.TaskUpdateInput{
		ID:     taskID,
		Status: "completed",
	})
	if err != nil {
		t.Fatal(err)
	}
	if result.IsError {
		t.Fatalf("unexpected error: %s", resultText(t, result))
	}

	// Verify status changed and surface removed.
	got, _ := store.Get(ctx, taskID)
	meta := metaMap(t, got.Metadata)
	if meta["status"] != "completed" {
		t.Errorf("expected status=completed: %s", meta)
	}
	if _, ok := meta["surface"]; ok {
		t.Errorf("surface should be removed on completion: %s", meta)
	}
}

func TestHandleTaskUpdate_Cancel(t *testing.T) {
	srv, store, _ := newTestServer(t)
	ctx := context.Background()

	srv.HandleTaskCreate(ctx, nil, mcpserver.TaskCreateInput{
		Content: "Task to cancel",
		Scope:   "claude",
	})
	facts, _ := store.List(ctx, memstore.QueryOpts{Subject: "todo", OnlyActive: true})
	taskID := facts[0].ID

	result, _, _ := srv.HandleTaskUpdate(ctx, nil, mcpserver.TaskUpdateInput{
		ID:     taskID,
		Status: "cancelled",
	})
	if result.IsError {
		t.Fatalf("unexpected error: %s", resultText(t, result))
	}

	got, _ := store.Get(ctx, taskID)
	meta := metaMap(t, got.Metadata)
	if meta["status"] != "cancelled" {
		t.Errorf("expected status=cancelled: %s", meta)
	}
	if _, ok := meta["surface"]; ok {
		t.Errorf("surface should be removed on cancellation: %s", meta)
	}
}

func TestHandleTaskUpdate_NotATask(t *testing.T) {
	srv, store, emb := newTestServer(t)
	ctx := context.Background()

	// Insert a regular fact (not a task).
	id := insertFact(t, store, emb, "Not a task", "matthew", "preference")

	result, _, _ := srv.HandleTaskUpdate(ctx, nil, mcpserver.TaskUpdateInput{
		ID:     id,
		Status: "completed",
	})
	assertRejected(t, result)
	text := resultText(t, result)
	if !strings.Contains(text, "not a task") {
		t.Errorf("expected 'not a task' message, got: %s", text)
	}
}

func TestHandleTaskUpdate_WithNote(t *testing.T) {
	srv, store, _ := newTestServer(t)
	ctx := context.Background()

	srv.HandleTaskCreate(ctx, nil, mcpserver.TaskCreateInput{
		Content: "Task with note",
		Scope:   "matthew",
	})
	facts, _ := store.List(ctx, memstore.QueryOpts{Subject: "todo", OnlyActive: true})
	taskID := facts[0].ID

	note := "Done via PR #42"
	result, _, _ := srv.HandleTaskUpdate(ctx, nil, mcpserver.TaskUpdateInput{
		ID:     taskID,
		Status: "completed",
		Note:   note,
	})
	if result.IsError {
		t.Fatalf("unexpected error: %s", resultText(t, result))
	}

	got, _ := store.Get(ctx, taskID)
	if !strings.Contains(string(got.Metadata), note) {
		t.Errorf("expected note in metadata: %s", got.Metadata)
	}
}

func TestHandleTaskUpdate_InvalidStatus(t *testing.T) {
	srv, _, _ := newTestServer(t)
	result, _, _ := srv.HandleTaskUpdate(context.Background(), nil, mcpserver.TaskUpdateInput{
		ID:     1,
		Status: "invalid",
	})
	assertRejected(t, result)
}

// --- memory_task_list tests ---

func TestHandleTaskList_Default(t *testing.T) {
	srv, _, _ := newTestServer(t)
	ctx := context.Background()

	srv.HandleTaskCreate(ctx, nil, mcpserver.TaskCreateInput{Content: "Task A", Scope: "matthew"})
	srv.HandleTaskCreate(ctx, nil, mcpserver.TaskCreateInput{Content: "Task B", Scope: "claude"})

	result, _, err := srv.HandleTaskList(ctx, nil, mcpserver.TaskListInput{})
	if err != nil {
		t.Fatal(err)
	}
	if result.IsError {
		t.Fatalf("unexpected error: %s", resultText(t, result))
	}
	text := resultText(t, result)
	if !strings.Contains(text, "Task A") || !strings.Contains(text, "Task B") {
		t.Errorf("expected both tasks, got: %s", text)
	}
}

func TestHandleTaskList_ByScope(t *testing.T) {
	srv, _, _ := newTestServer(t)
	ctx := context.Background()

	srv.HandleTaskCreate(ctx, nil, mcpserver.TaskCreateInput{Content: "Matthew's task", Scope: "matthew"})
	srv.HandleTaskCreate(ctx, nil, mcpserver.TaskCreateInput{Content: "Claude's task", Scope: "claude"})

	result, _, _ := srv.HandleTaskList(ctx, nil, mcpserver.TaskListInput{Scope: "matthew"})
	text := resultText(t, result)
	if !strings.Contains(text, "Matthew's task") {
		t.Errorf("expected matthew's task, got: %s", text)
	}
	if strings.Contains(text, "Claude's task") {
		t.Errorf("should not include claude's task, got: %s", text)
	}
}

func TestHandleTaskList_ByProject(t *testing.T) {
	srv, _, _ := newTestServer(t)
	ctx := context.Background()

	srv.HandleTaskCreate(ctx, nil, mcpserver.TaskCreateInput{Content: "Memstore task", Scope: "matthew", Project: "memstore"})
	srv.HandleTaskCreate(ctx, nil, mcpserver.TaskCreateInput{Content: "Other task", Scope: "matthew", Project: "smtpd"})

	result, _, _ := srv.HandleTaskList(ctx, nil, mcpserver.TaskListInput{Project: "memstore"})
	text := resultText(t, result)
	if !strings.Contains(text, "Memstore task") {
		t.Errorf("expected memstore task, got: %s", text)
	}
	if strings.Contains(text, "Other task") {
		t.Errorf("should not include smtpd task, got: %s", text)
	}
}

// TestFormatTaskRow_DisplaysStoredMetadata is a broad regression test for the pattern
// "list-output display fields show the request parameter instead of the row's own data".
// The original bug: HandleTaskList printed the queried `status` for every row, regardless
// of each task's actual stored status. The fix is to read every visible field from the
// fact's metadata. This test pins that behavior across all four metadata fields the row
// shows (status, scope, priority, due) and across all valid status values, so any
// regression that wires display back to a request parameter -- for any field -- fails here.
func TestFormatTaskRow_DisplaysStoredMetadata(t *testing.T) {
	cases := []struct {
		name     string
		metadata string
		wantSubs []string // every substring expected in the formatted row
	}{
		{
			name:     "pending",
			metadata: `{"status":"pending","scope":"matthew","priority":"high","due":"2026-05-01"}`,
			wantSubs: []string{"[pending]", "scope=matthew", "priority=high", "due=2026-05-01"},
		},
		{
			name:     "in_progress",
			metadata: `{"status":"in_progress","scope":"claude","priority":"normal"}`,
			wantSubs: []string{"[in_progress]", "scope=claude", "priority=normal"},
		},
		{
			name:     "completed",
			metadata: `{"status":"completed","scope":"collaborative","priority":"low"}`,
			wantSubs: []string{"[completed]", "scope=collaborative", "priority=low"},
		},
		{
			name:     "cancelled",
			metadata: `{"status":"cancelled","scope":"matthew","priority":"normal"}`,
			wantSubs: []string{"[cancelled]", "scope=matthew", "priority=normal"},
		},
		{
			name:     "missing_metadata_does_not_panic",
			metadata: ``,
			wantSubs: []string{"[]", "scope=", "priority="},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := memstore.Fact{
				ID:      42,
				Content: "task content",
			}
			if tc.metadata != "" {
				f.Metadata = json.RawMessage(tc.metadata)
			}
			fnc, err := mcpserver.NewFence()
			if err != nil {
				t.Fatalf("NewFence: %v", err)
			}
			row := mcpserver.FormatTaskRow(fnc, f)
			for _, want := range tc.wantSubs {
				if !strings.Contains(row, want) {
					t.Errorf("row should contain %q but does not.\nrow: %s", want, row)
				}
			}
		})
	}
}

// TestHandleTaskList_RowReflectsStoredStatus is the integration version of
// TestFormatTaskRow_DisplaysStoredMetadata: drives HandleTaskList end-to-end and
// confirms that every row in the response shows the row's own status. Catches the
// case where the response builder bypasses the formatter and re-introduces the
// "echo the request parameter" anti-pattern.
func TestHandleTaskList_RowReflectsStoredStatus(t *testing.T) {
	srv, _, _ := newTestServer(t)
	ctx := context.Background()

	// Create a task and walk it through pending → in_progress → completed,
	// querying for each status and asserting the formatted row matches.
	createResult, _, err := srv.HandleTaskCreate(ctx, nil, mcpserver.TaskCreateInput{
		Content: "transition task", Scope: "matthew",
	})
	if err != nil {
		t.Fatal(err)
	}
	id := extractTaskID(t, resultText(t, createResult))

	for _, status := range []string{"pending", "in_progress", "completed"} {
		if status != "pending" {
			if _, _, err := srv.HandleTaskUpdate(ctx, nil, mcpserver.TaskUpdateInput{
				ID: id, Status: status,
			}); err != nil {
				t.Fatalf("update to %s: %v", status, err)
			}
		}
		result, _, err := srv.HandleTaskList(ctx, nil, mcpserver.TaskListInput{Status: status})
		if err != nil {
			t.Fatal(err)
		}
		text := resultText(t, result)
		if !strings.Contains(text, "["+status+"]") {
			t.Errorf("status=%q: row should display [%s], got: %s", status, status, text)
		}
		// And of course the wrong statuses must NOT appear in the row.
		for _, other := range []string{"pending", "in_progress", "completed", "cancelled"} {
			if other == status {
				continue
			}
			if strings.Contains(text, "["+other+"]") {
				t.Errorf("status=%q: row should not display [%s], got: %s", status, other, text)
			}
		}
	}
}

// extractTaskID parses an "id=N" token out of a TaskCreate response.
func extractTaskID(t *testing.T, s string) int64 {
	t.Helper()
	_, rest, ok := strings.Cut(s, "id=")
	if !ok {
		t.Fatalf("no id= in response: %q", s)
	}
	end := strings.IndexAny(rest, ", )")
	if end < 0 {
		end = len(rest)
	}
	var n int64
	if _, err := fmt.Sscanf(rest[:end], "%d", &n); err != nil {
		t.Fatalf("parse id from %q: %v", rest[:end], err)
	}
	return n
}

func TestHandleTaskList_Empty(t *testing.T) {
	srv, _, _ := newTestServer(t)
	result, _, _ := srv.HandleTaskList(context.Background(), nil, mcpserver.TaskListInput{})
	text := resultText(t, result)
	if !strings.Contains(text, "No tasks found") {
		t.Errorf("expected 'No tasks found', got: %s", text)
	}
}

func TestHandleList_MetadataFilter(t *testing.T) {
	srv, store, _ := newTestServer(t)
	ctx := context.Background()

	store.Insert(ctx, memstore.Fact{
		Content:  "fact A",
		Subject:  "X",
		Category: "test",
		Metadata: []byte(`{"project":"memstore"}`),
	})
	store.Insert(ctx, memstore.Fact{
		Content:  "fact B",
		Subject:  "X",
		Category: "test",
		Metadata: []byte(`{"project":"other"}`),
	})
	store.Insert(ctx, memstore.Fact{
		Content:  "fact C",
		Subject:  "X",
		Category: "test",
		// No metadata.
	})

	result, _, err := srv.HandleList(ctx, nil, mcpserver.ListInput{
		Metadata: map[string]any{"project": "memstore"},
	})
	if err != nil {
		t.Fatal(err)
	}
	text := resultText(t, result)
	if !strings.Contains(text, "fact A") {
		t.Errorf("expected fact A, got: %s", text)
	}
	if strings.Contains(text, "fact B") || strings.Contains(text, "fact C") {
		t.Errorf("should only include fact A, got: %s", text)
	}
	if !strings.Contains(text, "1 memories listed") {
		t.Errorf("expected 1 result, got: %s", text)
	}
}

// --- memory_link / memory_unlink / memory_get_links / memory_update_link tests ---

func TestHandleLink_Basic(t *testing.T) {
	srv, store, emb := newTestServer(t)
	ctx := context.Background()

	a := insertFact(t, store, emb, "Entry Hall", "hall", "note")
	b := insertFact(t, store, emb, "Guard Room", "guard-room", "note")

	result, _, err := srv.HandleLink(ctx, nil, mcpserver.LinkInput{
		SourceID: a,
		TargetID: b,
		LinkType: "passage",
		Label:    "east door",
	})
	if err != nil {
		t.Fatal(err)
	}
	if result.IsError {
		t.Fatalf("unexpected error: %s", resultText(t, result))
	}
	text := resultText(t, result)
	if !strings.Contains(text, "Linked") {
		t.Errorf("expected success message, got: %s", text)
	}
	if !strings.Contains(text, "passage") {
		t.Errorf("expected link type in response, got: %s", text)
	}
}

func TestHandleLink_DefaultsType(t *testing.T) {
	srv, store, emb := newTestServer(t)
	ctx := context.Background()

	a := insertFact(t, store, emb, "Room A", "room-a", "note")
	b := insertFact(t, store, emb, "Room B", "room-b", "note")

	result, _, err := srv.HandleLink(ctx, nil, mcpserver.LinkInput{
		SourceID: a,
		TargetID: b,
	})
	if err != nil {
		t.Fatal(err)
	}
	if result.IsError {
		t.Fatalf("unexpected error: %s", resultText(t, result))
	}
	if !strings.Contains(resultText(t, result), "reference") {
		t.Error("expected default link type 'reference'")
	}
}

func TestHandleLink_MissingSourceID(t *testing.T) {
	srv, _, _ := newTestServer(t)
	ctx := context.Background()

	result, _, err := srv.HandleLink(ctx, nil, mcpserver.LinkInput{TargetID: 1})
	if err != nil {
		t.Fatal(err)
	}
	assertRejected(t, result)
}

func TestHandleUnlink(t *testing.T) {
	srv, store, emb := newTestServer(t)
	ctx := context.Background()

	a := insertFact(t, store, emb, "Room A", "room-a", "note")
	b := insertFact(t, store, emb, "Room B", "room-b", "note")

	linkResult, _, _ := srv.HandleLink(ctx, nil, mcpserver.LinkInput{
		SourceID: a,
		TargetID: b,
		LinkType: "passage",
	})
	if linkResult.IsError {
		t.Fatalf("setup: %s", resultText(t, linkResult))
	}

	// Extract link ID from response text.
	text := resultText(t, linkResult)
	var linkID int64
	if _, err := fmt.Sscanf(text, "Linked (link_id=%d", &linkID); err != nil {
		t.Fatalf("could not parse link ID from %q: %v", text, err)
	}

	result, _, err := srv.HandleUnlink(ctx, nil, mcpserver.UnlinkInput{LinkID: linkID})
	if err != nil {
		t.Fatal(err)
	}
	if result.IsError {
		t.Fatalf("HandleUnlink error: %s", resultText(t, result))
	}
	if !strings.Contains(resultText(t, result), "Deleted") {
		t.Errorf("expected deleted message, got: %s", resultText(t, result))
	}
}

func TestHandleGetLinks_Basic(t *testing.T) {
	srv, store, emb := newTestServer(t)
	ctx := context.Background()

	hall := insertFact(t, store, emb, "Entry Hall with torches", "hall", "note")
	guard := insertFact(t, store, emb, "Guard barracks", "guard-room", "note")

	if _, _, err := srv.HandleLink(ctx, nil, mcpserver.LinkInput{
		SourceID: hall,
		TargetID: guard,
		LinkType: "passage",
		Label:    "north door",
	}); err != nil {
		t.Fatal(err)
	}

	result, _, err := srv.HandleGetLinks(ctx, nil, mcpserver.GetLinksInput{
		FactID: hall,
	})
	if err != nil {
		t.Fatal(err)
	}
	if result.IsError {
		t.Fatalf("HandleGetLinks error: %s", resultText(t, result))
	}
	text := resultText(t, result)
	if !strings.Contains(text, "passage") {
		t.Errorf("expected link type in response, got: %s", text)
	}
	if !strings.Contains(text, "north door") {
		t.Errorf("expected label in response, got: %s", text)
	}
	if !strings.Contains(text, "guard-room") {
		t.Errorf("expected neighbor subject in response, got: %s", text)
	}
}

func TestHandleGetLinks_InboundDirection(t *testing.T) {
	srv, store, emb := newTestServer(t)
	ctx := context.Background()

	a := insertFact(t, store, emb, "Room A", "room-a", "note")
	b := insertFact(t, store, emb, "Room B", "room-b", "note")

	srv.HandleLink(ctx, nil, mcpserver.LinkInput{ //nolint:errcheck // fixture link; a failure surfaces via the assertions below
		SourceID: a,
		TargetID: b,
		LinkType: "passage",
	})

	// Outbound from B: none (directed edge only goes A->B).
	outResult, _, _ := srv.HandleGetLinks(ctx, nil, mcpserver.GetLinksInput{
		FactID:    b,
		Direction: "outbound",
	})
	if strings.Contains(resultText(t, outResult), "passage") {
		t.Error("expected no outbound links from B (directed edge)")
	}

	// Inbound to B: should find the A->B edge.
	inResult, _, _ := srv.HandleGetLinks(ctx, nil, mcpserver.GetLinksInput{
		FactID:    b,
		Direction: "inbound",
	})
	if !strings.Contains(resultText(t, inResult), "passage") {
		t.Errorf("expected passage in inbound result, got: %s", resultText(t, inResult))
	}
}

func TestHandleGetLinks_NoLinks(t *testing.T) {
	srv, store, emb := newTestServer(t)
	ctx := context.Background()

	id := insertFact(t, store, emb, "Isolated Room", "isolated", "note")

	result, _, err := srv.HandleGetLinks(ctx, nil, mcpserver.GetLinksInput{FactID: id})
	if err != nil {
		t.Fatal(err)
	}
	if result.IsError {
		t.Fatalf("unexpected error: %s", resultText(t, result))
	}
	if !strings.Contains(resultText(t, result), "No links") {
		t.Errorf("expected 'No links' message, got: %s", resultText(t, result))
	}
}

func TestHandleUpdateLink(t *testing.T) {
	srv, store, emb := newTestServer(t)
	ctx := context.Background()

	a := insertFact(t, store, emb, "Room A", "room-a", "note")
	b := insertFact(t, store, emb, "Room B", "room-b", "note")

	linkResult, _, _ := srv.HandleLink(ctx, nil, mcpserver.LinkInput{
		SourceID: a,
		TargetID: b,
		LinkType: "passage",
		Label:    "old label",
	})
	text := resultText(t, linkResult)
	var linkID int64
	fmt.Sscanf(text, "Linked (link_id=%d", &linkID)

	result, _, err := srv.HandleUpdateLink(ctx, nil, mcpserver.UpdateLinkInput{
		LinkID:   linkID,
		Label:    "new label",
		Metadata: map[string]any{"dc": 15},
	})
	if err != nil {
		t.Fatal(err)
	}
	if result.IsError {
		t.Fatalf("HandleUpdateLink error: %s", resultText(t, result))
	}
	if !strings.Contains(resultText(t, result), "Updated") {
		t.Errorf("expected updated message, got: %s", resultText(t, result))
	}
}

// --- memory_get_context tests ---

func insertFactFull(t *testing.T, store teststore.Store, embedder *mockEmbedder, f memstore.Fact) int64 {
	t.Helper()
	ctx := context.Background()
	emb, err := embedding.Single(ctx, embedder, f.Content)
	if err != nil {
		t.Fatal(err)
	}
	f.Embedding = emb
	id, err := store.Insert(ctx, f)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func TestHandleGetContext_EmptyTask(t *testing.T) {
	srv, _, _ := newTestServer(t)
	result, _, _ := srv.HandleGetContext(context.Background(), nil, mcpserver.GetContextInput{})
	assertInvalidInput(t, result, "task is required")
}

func TestHandleGetContext_NoResults(t *testing.T) {
	srv, _, _ := newTestServer(t)
	result, _, _ := srv.HandleGetContext(context.Background(), nil, mcpserver.GetContextInput{
		Task: "something completely unrelated",
	})
	if result.IsError {
		t.Errorf("unexpected error: %s", resultText(t, result))
	}
	text := resultText(t, result)
	if !strings.Contains(text, "No relevant context") {
		t.Errorf("expected no-results message, got: %s", text)
	}
}

func TestHandleGetContext_InvariantsInjected(t *testing.T) {
	srv, store, emb := newTestServer(t)
	ctx := context.Background()

	// Store a regular fact with subsystem=feeds that will match the search.
	insertFactFull(t, store, emb, memstore.Fact{
		Content:   "Feed fetcher uses exponential backoff for retries",
		Subject:   "herald",
		Category:  "project",
		Subsystem: "feeds",
	})

	// Store an invariant for that subsystem.
	invID := insertFactFull(t, store, emb, memstore.Fact{
		Content:   "Never retry on HTTP 404 -- mark feed dead instead",
		Subject:   "herald",
		Category:  "note",
		Kind:      "invariant",
		Subsystem: "feeds",
	})

	result, _, _ := srv.HandleGetContext(ctx, nil, mcpserver.GetContextInput{
		Task:    "add retry logic to feed fetcher",
		Subject: "herald",
	})
	if result.IsError {
		t.Fatalf("unexpected error: %s", resultText(t, result))
	}
	text := resultText(t, result)

	if !strings.Contains(text, "invariants") {
		t.Error("expected invariants section in output")
	}
	if !strings.Contains(text, fmt.Sprintf("id=%d", invID)) {
		t.Errorf("expected invariant fact id=%d in output, got:\n%s", invID, text)
	}
	if !strings.Contains(text, "Never retry on HTTP 404") {
		t.Error("expected invariant content in output")
	}
}

func TestHandleGetContext_TriggersMatched(t *testing.T) {
	srv, store, emb := newTestServer(t)
	ctx := context.Background()

	// Store a trigger fact whose content matches the task.
	trigID := insertFactFull(t, store, emb, memstore.Fact{
		Content:  "When adding auth: always use PKCE S256, never implicit flow",
		Subject:  "herald",
		Category: "note",
		Kind:     "trigger",
	})

	// Store a regular fact so search returns something.
	insertFactFull(t, store, emb, memstore.Fact{
		Content:  "Auth module handles login sessions",
		Subject:  "herald",
		Category: "project",
	})

	result, _, _ := srv.HandleGetContext(ctx, nil, mcpserver.GetContextInput{
		Task:    "implement auth login flow",
		Subject: "herald",
	})
	if result.IsError {
		t.Fatalf("unexpected error: %s", resultText(t, result))
	}
	text := resultText(t, result)

	if !strings.Contains(text, fmt.Sprintf("id=%d", trigID)) {
		t.Errorf("expected trigger fact id=%d in output, got:\n%s", trigID, text)
	}
}

func TestHandleGetContext_SubjectAndSubsystemHeader(t *testing.T) {
	srv, store, emb := newTestServer(t)
	ctx := context.Background()

	insertFactFull(t, store, emb, memstore.Fact{
		Content:   "Feed fetcher polls every 15 minutes",
		Subject:   "herald",
		Category:  "project",
		Subsystem: "feeds",
	})

	result, _, _ := srv.HandleGetContext(ctx, nil, mcpserver.GetContextInput{
		Task:    "update feed polling interval",
		Subject: "herald",
	})
	text := resultText(t, result)

	if !strings.Contains(text, "[subject: herald") {
		t.Errorf("expected subject header, got:\n%s", text)
	}
	if !strings.Contains(text, "feeds") {
		t.Errorf("expected subsystem in header, got:\n%s", text)
	}
}

// --- memory_curate_context tests ---

// fakeCurator returns only the facts whose IDs are in the keep set.
type fakeCurator struct {
	keepIDs   []int64
	rationale string
	err       error
}

func (f fakeCurator) Curate(_ context.Context, _ string, candidates []memstore.Fact, _ int) ([]memstore.Fact, string, error) {
	if f.err != nil {
		return nil, "", f.err
	}
	keep := make(map[int64]bool)
	for _, id := range f.keepIDs {
		keep[id] = true
	}
	var out []memstore.Fact
	for _, c := range candidates {
		if keep[c.ID] {
			out = append(out, c)
		}
	}
	return out, f.rationale, nil
}

func insertBasicFact(t *testing.T, store teststore.Store, content, subject string) int64 {
	t.Helper()
	id, err := store.Insert(context.Background(), memstore.Fact{
		Content:  content,
		Subject:  subject,
		Category: "note",
	})
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func TestHandleCurateContext_NoFactIDs(t *testing.T) {
	srv, _, _ := newTestServer(t)
	result, _, _ := srv.HandleCurateContext(context.Background(), nil, mcpserver.CurateContextInput{
		Task: "do something",
	})
	assertInvalidInput(t, result, "fact_ids is required")
}

func TestHandleCurateContext_NoTask(t *testing.T) {
	srv, _, _ := newTestServer(t)
	result, _, _ := srv.HandleCurateContext(context.Background(), nil, mcpserver.CurateContextInput{
		FactIDs: []int64{1},
	})
	assertInvalidInput(t, result, "task is required")
}

func TestHandleCurateContext_NopCurator(t *testing.T) {
	// Default server uses NopCurator -- returns top maxOutput unfiltered.
	srv, store, _ := newTestServer(t)
	id1 := insertBasicFact(t, store, "fact one", "proj")
	id2 := insertBasicFact(t, store, "fact two", "proj")
	id3 := insertBasicFact(t, store, "fact three", "proj")

	result, _, _ := srv.HandleCurateContext(context.Background(), nil, mcpserver.CurateContextInput{
		Task:      "build a feature",
		FactIDs:   []int64{id1, id2, id3},
		MaxOutput: 2,
	})
	if result.IsError {
		t.Fatalf("unexpected error: %s", resultText(t, result))
	}
	text := resultText(t, result)
	// NopCurator returns first 2.
	if !strings.Contains(text, fmt.Sprintf("id=%d", id1)) {
		t.Errorf("expected id=%d in output, got:\n%s", id1, text)
	}
	if !strings.Contains(text, fmt.Sprintf("id=%d", id2)) {
		t.Errorf("expected id=%d in output, got:\n%s", id2, text)
	}
	if strings.Contains(text, fmt.Sprintf("id=%d", id3)) {
		t.Errorf("expected id=%d to be excluded (maxOutput=2), got:\n%s", id3, text)
	}
}

func TestHandleCurateContext_FakeCuratorSelects(t *testing.T) {
	srv, store, _ := newTestServerWithConfig(t, mcpserver.Config{
		Curator: fakeCurator{rationale: "only the important one"},
	})
	id1 := insertBasicFact(t, store, "important fact", "proj")
	id2 := insertBasicFact(t, store, "unimportant fact", "proj")

	// fakeCurator with no keepIDs returns nothing -- verify graceful empty output.
	result, _, _ := srv.HandleCurateContext(context.Background(), nil, mcpserver.CurateContextInput{
		Task:    "build a feature",
		FactIDs: []int64{id1, id2},
	})
	if result.IsError {
		t.Fatalf("unexpected error: %s", resultText(t, result))
	}
	_ = resultText(t, result) // just verify it doesn't panic
}

func TestHandleCurateContext_FakeCuratorWithKeep(t *testing.T) {
	var keepID int64
	srv, store, _ := newTestServerWithConfig(t, mcpserver.Config{
		// keepIDs will be set after insert -- use a wrapper that captures the variable.
		Curator: &dynamicFakeCurator{rationale: "only essential", keepFn: func() []int64 {
			return []int64{keepID}
		}},
	})
	keepID = insertBasicFact(t, store, "essential fact", "proj")
	skipID := insertBasicFact(t, store, "skip this", "proj")

	result, _, _ := srv.HandleCurateContext(context.Background(), nil, mcpserver.CurateContextInput{
		Task:    "build a feature",
		FactIDs: []int64{keepID, skipID},
	})
	text := resultText(t, result)
	if !strings.Contains(text, fmt.Sprintf("id=%d", keepID)) {
		t.Errorf("expected essential fact id=%d, got:\n%s", keepID, text)
	}
	if strings.Contains(text, fmt.Sprintf("id=%d", skipID)) {
		t.Errorf("expected skip fact id=%d excluded, got:\n%s", skipID, text)
	}
	if !strings.Contains(text, "only essential") {
		t.Errorf("expected rationale in output, got:\n%s", text)
	}
}

func TestHandleCurateContext_CuratorError_Fallback(t *testing.T) {
	srv, store, _ := newTestServerWithConfig(t, mcpserver.Config{
		Curator: fakeCurator{err: fmt.Errorf("model unavailable")},
	})
	id1 := insertBasicFact(t, store, "fallback fact", "proj")

	result, _, _ := srv.HandleCurateContext(context.Background(), nil, mcpserver.CurateContextInput{
		Task:      "build a feature",
		FactIDs:   []int64{id1},
		MaxOutput: 5,
	})
	if result.IsError {
		t.Fatalf("expected graceful fallback, got error: %s", resultText(t, result))
	}
	text := resultText(t, result)
	// Fallback message should be present.
	if !strings.Contains(text, "curation failed") {
		t.Errorf("expected fallback message, got:\n%s", text)
	}
	if !strings.Contains(text, fmt.Sprintf("id=%d", id1)) {
		t.Errorf("expected fallback to include id=%d, got:\n%s", id1, text)
	}
}

func TestHandleCurateContext_UnknownIDs(t *testing.T) {
	srv, _, _ := newTestServer(t)
	result, _, _ := srv.HandleCurateContext(context.Background(), nil, mcpserver.CurateContextInput{
		Task:    "build a feature",
		FactIDs: []int64{99999, 99998},
	})
	if result.IsError {
		t.Fatalf("unexpected error: %s", resultText(t, result))
	}
	if !strings.Contains(resultText(t, result), "No active facts") {
		t.Error("expected no-facts message for unknown IDs")
	}
}

// dynamicFakeCurator allows keepFn to be set before use, so IDs inserted
// after construction can be referenced.
type dynamicFakeCurator struct {
	keepFn    func() []int64
	rationale string
}

func (d *dynamicFakeCurator) Curate(_ context.Context, _ string, candidates []memstore.Fact, _ int) ([]memstore.Fact, string, error) {
	keep := make(map[int64]bool)
	for _, id := range d.keepFn() {
		keep[id] = true
	}
	var out []memstore.Fact
	for _, c := range candidates {
		if keep[c.ID] {
			out = append(out, c)
		}
	}
	return out, d.rationale, nil
}

// insertAgentRoutingFact inserts a fact with subsystem "agent-routing" and agent metadata.
func insertAgentRoutingFact(t *testing.T, store teststore.Store, embedder *mockEmbedder, content, subject, agentName string, domains []string) int64 {
	t.Helper()
	ctx := context.Background()
	emb, err := embedding.Single(ctx, embedder, content)
	if err != nil {
		t.Fatal(err)
	}
	meta := map[string]any{"agent_name": agentName, "domains": domains}
	metaJSON, _ := json.Marshal(meta)
	id, err := store.Insert(ctx, memstore.Fact{
		Content:   content,
		Subject:   subject,
		Category:  "project",
		Subsystem: "agent-routing",
		Kind:      "convention",
		Metadata:  metaJSON,
		Embedding: emb,
	})
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// --- memory_suggest_agent tests ---

func TestHandleSuggestAgent_EmptyTask(t *testing.T) {
	srv, _, _ := newTestServer(t)
	result, _, err := srv.HandleSuggestAgent(context.Background(), nil, mcpserver.SuggestAgentInput{})
	if err != nil {
		t.Fatal(err)
	}
	assertInvalidInput(t, result, "task is required")
}

func TestHandleSuggestAgent_NoRoutingFacts(t *testing.T) {
	srv, _, _ := newTestServer(t)
	result, _, err := srv.HandleSuggestAgent(context.Background(), nil, mcpserver.SuggestAgentInput{
		Task: "review security of the auth module",
	})
	if err != nil {
		t.Fatal(err)
	}
	text := resultText(t, result)
	if !strings.Contains(text, "No agent-routing facts found") {
		t.Fatalf("expected seeding instructions, got: %s", text)
	}
}

func TestHandleSuggestAgent_DomainMatch(t *testing.T) {
	srv, store, embedder := newTestServer(t)
	ctx := context.Background()

	insertAgentRoutingFact(t, store, embedder,
		"Use for reviewing code security, auth flows, and vulnerability analysis",
		"global", "security-reviewer", []string{"security", "auth", "vulnerability"})
	insertAgentRoutingFact(t, store, embedder,
		"Use for optimizing performance hotspots and latency issues",
		"global", "performance-reviewer", []string{"performance", "latency", "optimization"})

	result, _, err := srv.HandleSuggestAgent(ctx, nil, mcpserver.SuggestAgentInput{
		Task: "review the security of the login auth flow",
	})
	if err != nil {
		t.Fatal(err)
	}
	text := resultText(t, result)
	if !strings.Contains(text, "security-reviewer") {
		t.Fatalf("expected security-reviewer in results, got: %s", text)
	}
	// security-reviewer should be listed before performance-reviewer (or performance may not appear)
	secIdx := strings.Index(text, "security-reviewer")
	perfIdx := strings.Index(text, "performance-reviewer")
	if perfIdx != -1 && perfIdx < secIdx {
		t.Fatalf("expected security-reviewer ranked above performance-reviewer:\n%s", text)
	}
}

func TestHandleSuggestAgent_ContentKeywordMatch(t *testing.T) {
	srv, store, embedder := newTestServer(t)
	ctx := context.Background()

	// Agent with no domain overlap but content keyword match
	insertAgentRoutingFact(t, store, embedder,
		"Use for debugging complex race conditions and concurrency issues",
		"global", "debugger", []string{"debugging", "race-condition"})

	result, _, err := srv.HandleSuggestAgent(ctx, nil, mcpserver.SuggestAgentInput{
		Task: "investigate the concurrency issue in the worker pool",
	})
	if err != nil {
		t.Fatal(err)
	}
	text := resultText(t, result)
	if !strings.Contains(text, "debugger") {
		t.Fatalf("expected debugger from content keyword match, got: %s", text)
	}
}

func TestHandleSuggestAgent_SubjectScoped(t *testing.T) {
	srv, store, embedder := newTestServer(t)
	ctx := context.Background()

	// Global agent
	insertAgentRoutingFact(t, store, embedder,
		"General code review agent",
		"global", "code-reviewer", []string{"review", "code"})
	// Project-scoped agent
	insertAgentRoutingFact(t, store, embedder,
		"Herald-specific feed parsing reviewer",
		"herald", "feed-reviewer", []string{"review", "feeds"})

	// Query scoped to herald -- should get both herald-specific and global
	result, _, err := srv.HandleSuggestAgent(ctx, nil, mcpserver.SuggestAgentInput{
		Task:    "review the feed parsing code",
		Subject: "herald",
	})
	if err != nil {
		t.Fatal(err)
	}
	text := resultText(t, result)
	if !strings.Contains(text, "feed-reviewer") {
		t.Fatalf("expected project-scoped feed-reviewer, got: %s", text)
	}
	// Global agent should also appear (has "review" domain)
	if !strings.Contains(text, "code-reviewer") {
		t.Fatalf("expected global code-reviewer as fallback, got: %s", text)
	}
}

func TestHandleSuggestAgent_NoMatches(t *testing.T) {
	srv, store, embedder := newTestServer(t)
	ctx := context.Background()

	insertAgentRoutingFact(t, store, embedder,
		"Use for security analysis",
		"global", "security-reviewer", []string{"security", "vulnerability"})

	result, _, err := srv.HandleSuggestAgent(ctx, nil, mcpserver.SuggestAgentInput{
		Task: "deploy to production",
	})
	if err != nil {
		t.Fatal(err)
	}
	text := resultText(t, result)
	if !strings.Contains(text, "No agents matched") {
		t.Fatalf("expected no-match message, got: %s", text)
	}
}

func TestHandleSuggestAgent_ConfidenceLevels(t *testing.T) {
	srv, store, embedder := newTestServer(t)
	ctx := context.Background()

	// High-scoring agent (multiple domain matches)
	insertAgentRoutingFact(t, store, embedder,
		"Reviews security vulnerabilities and auth bypass issues",
		"global", "security-reviewer", []string{"security", "auth", "vulnerability"})
	// Lower-scoring agent (single weaker match)
	insertAgentRoutingFact(t, store, embedder,
		"General code quality and style review",
		"global", "quality-reviewer", []string{"quality", "style"})

	result, _, err := srv.HandleSuggestAgent(ctx, nil, mcpserver.SuggestAgentInput{
		Task: "check for security vulnerability in auth handler",
	})
	if err != nil {
		t.Fatal(err)
	}
	text := resultText(t, result)
	if !strings.Contains(text, "high") {
		t.Fatalf("expected high confidence for top match, got: %s", text)
	}
}

// scoringReranker is a deterministic reranker for floor tests: the floor only
// engages when rerank actually ran, so exercising it needs a scorer.
type scoringReranker struct{ score func(doc string) float64 }

func (r *scoringReranker) Model() string { return "fake-reranker" }

func (r *scoringReranker) Rerank(_ context.Context, req embedding.RerankRequest) ([]embedding.RerankResult, error) {
	out := make([]embedding.RerankResult, len(req.Documents))
	for i, d := range req.Documents {
		out[i] = embedding.RerankResult{Index: i, Score: r.score(d)}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Score > out[j].Score })
	return out, nil
}

// getContextResultFromEnvelope recovers the typed context result from the sealed
// payload, the same hop in as searchResultFromEnvelope.
func getContextResultFromEnvelope(t *testing.T, env fence.Envelope) mcpserver.GetContextResult {
	t.Helper()
	var out mcpserver.GetContextResult
	if err := json.Unmarshal([]byte(env.Unseal()), &out); err != nil {
		t.Fatalf("unseal context result: %v", err)
	}
	return out
}

// searchResultFromEnvelope recovers the typed search result from the sealed
// payload. Read tools return an envelope, so the struct comes back one hop in.
func searchResultFromEnvelope(t *testing.T, env fence.Envelope) mcpserver.SearchResult {
	t.Helper()
	var out mcpserver.SearchResult
	if err := json.Unmarshal([]byte(env.Unseal()), &out); err != nil {
		t.Fatalf("unseal search result: %v", err)
	}
	return out
}

// brokenStore is a store whose backend has gone away: every call the handlers
// under test make fails outright. It stands in for closing the database out
// from under a live server, which no longer has a backend-neutral spelling.
type brokenStore struct{ teststore.Store }

var errBackendGone = errors.New("backend gone")

func (brokenStore) Search(context.Context, string, memstore.SearchOpts) ([]memstore.SearchResult, error) {
	return nil, errBackendGone
}
func (brokenStore) SearchFTS(context.Context, string, memstore.SearchOpts) ([]memstore.SearchResult, error) {
	return nil, errBackendGone
}
func (brokenStore) Get(context.Context, int64) (*memstore.Fact, error) { return nil, errBackendGone }
func (brokenStore) Delete(context.Context, int64) error                { return errBackendGone }
func (brokenStore) History(context.Context, int64, string) ([]memstore.HistoryEntry, error) {
	return nil, errBackendGone
}

// metaMap decodes a fact's metadata for assertions. Backends store JSON in
// their own formatting (jsonb reflows whitespace), so tests compare values,
// never substrings.
func metaMap(t *testing.T, raw []byte) map[string]any {
	t.Helper()
	m := map[string]any{}
	if len(raw) == 0 {
		return m
	}
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("metadata is not JSON: %v: %s", err, raw)
	}
	return m
}

// Package httpapi provides an HTTP/JSON API handler that wraps a memstore.Store.
// It is used by the memstored daemon and can be mounted on any HTTP server.
//
// Architectural boundary: httpapi must not import pgstore or any other concrete
// store implementation. All storage is accessed through memstore interfaces
// (Store, SessionStore, Embedder, Generator). Composition happens in cmd/memstored.
package httpapi

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"github.com/matthewjhunter/memstore/internal/rawstore"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/infodancer/smoke"
	"github.com/infodancer/web/paging"
	"github.com/matthewjhunter/go-embedding"
	"github.com/matthewjhunter/memstore"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// TokenVerifier resolves a presented bearer token to an Identity. It is the
// integration seam between httpapi and any concrete token store (currently
// pgstore.TokenStore). Returning a non-nil error means "401, do not auth";
// callers must not leak the underlying reason in the response body.
type TokenVerifier interface {
	VerifyToken(ctx context.Context, token string) (Identity, error)
}

// scopedStoreKey and scopedSessionKey are unexported context keys that carry the
// per-request scoped store and session store resolved in ServeHTTP. Using
// distinct named types prevents collisions with other context values.
type scopedStoreKey struct{}
type scopedSessionKey struct{}

// storeFromCtx returns the per-request scoped store set by ServeHTTP, or the
// handler's base store when the key is absent (e.g. in tests that bypass
// ServeHTTP).
func storeFromCtx(ctx context.Context, base memstore.Store) memstore.Store {
	if s, ok := ctx.Value(scopedStoreKey{}).(memstore.Store); ok {
		return s
	}
	return base
}

// sessionFromCtx returns the per-request scoped session store set by ServeHTTP,
// or the handler's base session store when the key is absent.
func sessionFromCtx(ctx context.Context, base memstore.SessionStore) memstore.SessionStore {
	if s, ok := ctx.Value(scopedSessionKey{}).(memstore.SessionStore); ok {
		return s
	}
	return base
}

// Handler serves the memstore HTTP API.
type Handler struct {
	logger       *slog.Logger // nil means slog.Default(); see WithLogger
	store        memstore.Store
	embedder     embedding.Embedder
	generator    memstore.Generator
	sessionCtx   *SessionContext
	sessionStore memstore.SessionStore
	extractQueue *ExtractQueue
	apiKey       string            // legacy single-key fallback (empty = no legacy check)
	tokens       TokenVerifier     // multi-token path (nil = no token store wired up)
	resource     ProtectedResource // OAuth discovery; zero value = not configured
	mux          *smoke.Mux        // records a route spec per registration for smoke coverage

	reranker     embedding.Reranker // nil = recall stays first-stage only
	taskSelector memstore.TaskSelector

	rawStore           *rawstore.Store // nil = raw transcripts are not kept
	maxTranscriptBytes int64           // decompressed cap for one transcript; 0 = default
	taskSelectorName   string
	rerankMode         memstore.RerankMode
	rerankThreshold    float64
	rerankPoolSize     int // search candidate pool cap; 0 = built-in default
	recallPoolSize     int // recall candidate pool cap; 0 = built-in default
	rerankDocBytes     int // search per-doc truncation budget; 0 = built-in default
	recallDocBytes     int // recall per-doc truncation budget; 0 = built-in default

	maxBodyBytes int64  // cap applied to every request body; default 64 MB
	version      string // announced to authenticated callers in the Server header; empty announces nothing

	hintMinSimilarity float64 // cosine a hint must reach against the prompt to be shown

	// schemas caches tool schemas across requests, so a per-request server does
	// not re-reflect over unchanging Go types. See mcp.go.
	schemas *mcp.SchemaCache

	// mcpHTTP is the SDK transport serving POST /mcp. Built once; the part that
	// varies per request is the server it is handed, not the transport. See
	// mcp.go.
	mcpHTTP *mcp.StreamableHTTPHandler
}

// HandlerOpt configures optional Handler fields.
type HandlerOpt func(*Handler)

// WithGenerator sets the LLM generator for the /v1/generate endpoints.
func WithGenerator(g memstore.Generator) HandlerOpt {
	return func(h *Handler) { h.generator = g }
}

// WithLogger routes the handler's own lines to logger. A handler built
// without one logs through slog.Default(), which the daemon sets: an embedded
// caller should not have to configure logging to hear about a failure.
func WithLogger(logger *slog.Logger) HandlerOpt {
	return func(h *Handler) { h.logger = logger }
}

// log returns the handler's logger, or the process default.
func (h *Handler) log() *slog.Logger {
	if h.logger != nil {
		return h.logger
	}
	return slog.Default()
}

// WithSessionContext sets the session context tracker for the /v1/recall endpoint.
func WithSessionContext(sc *SessionContext) HandlerOpt {
	return func(h *Handler) { h.sessionCtx = sc }
}

// WithSessionStore enables persistence of Claude Code session events.
func WithSessionStore(ss memstore.SessionStore) HandlerOpt {
	return func(h *Handler) { h.sessionStore = ss }
}

// WithExtractQueue enables post-session fact extraction.
func WithExtractQueue(eq *ExtractQueue) HandlerOpt {
	return func(h *Handler) { h.extractQueue = eq }
}

// WithReranker enables second-stage reranking, using the given reranker under
// the supplied policy. Mode/Threshold drive the /v1/recall pipeline; Candidates
// caps the per-request search default pool and RecallCandidates caps the recall
// pool (separate because recall runs per-prompt under a tight budget). A
// disabled mode (RerankOff) leaves recall first-stage only even if a reranker is
// passed. The reranker should be the same instance set on the store.
func WithReranker(rr embedding.Reranker, pol memstore.RerankPolicy) HandlerOpt {
	return func(h *Handler) {
		h.reranker = rr
		h.rerankMode = pol.Mode
		h.rerankThreshold = pol.Threshold
		h.rerankPoolSize = pol.Candidates
		h.recallPoolSize = pol.RecallCandidates
		h.rerankDocBytes = pol.DocBytes
		h.recallDocBytes = pol.RecallDocBytes
	}
}

// WithTokenVerifier enables bearer-token auth backed by the given verifier
// (typically a pgstore.TokenStore). When set, requests must carry a valid
// token; the legacy single-key check is bypassed.
// WithTaskSelector sets the policy behind POST /v1/tasks/select. The default
// is memstore.HeuristicSelector; memstored builds one from
// MEMSTORE_TASK_SELECTOR.
func WithTaskSelector(sel memstore.TaskSelector, name string) HandlerOpt {
	return func(h *Handler) {
		h.taskSelector = sel
		h.taskSelectorName = name
	}
}

func WithTokenVerifier(v TokenVerifier) HandlerOpt {
	return func(h *Handler) { h.tokens = v }
}

// WithProtectedResource tells the API how to describe itself as an OAuth
// protected resource, so a 401 on the MCP endpoint can point a client at the
// metadata document. The document itself is served by Mount, not here -- see
// protectedresource.go. Without this, no challenge is emitted and behaviour is
// exactly as before.
func WithProtectedResource(p ProtectedResource) HandlerOpt {
	return func(h *Handler) { h.resource = p }
}

// WithHintMinSimilarity sets the cosine similarity a pending hint must reach
// against the prompt before POST /v1/context/hints/render shows it. The
// default is DefaultHintMinSimilarity; memstored reads
// MEMSTORE_HINT_MIN_SIMILARITY.
func WithHintMinSimilarity(v float64) HandlerOpt {
	return func(h *Handler) { h.hintMinSimilarity = v }
}

// WithMaxBodyBytes caps the request body size accepted by any endpoint.
func WithMaxBodyBytes(n int64) HandlerOpt {
	return func(h *Handler) { h.maxBodyBytes = n }
}

// WithVersion sets the version the daemon announces in the Server header of
// responses to authenticated callers, as "memstored/<version>". A client uses
// it to tell which daemon it is talking to. Empty, the default, announces
// nothing.
func WithVersion(v string) HandlerOpt {
	return func(h *Handler) { h.version = v }
}

// New creates an API handler backed by the given store.
// If apiKey is non-empty, requests must include Authorization: Bearer <key>.
func New(store memstore.Store, embedder embedding.Embedder, apiKey string, opts ...HandlerOpt) *Handler {
	h := &Handler{
		store:        store,
		embedder:     embedder,
		apiKey:       apiKey,
		mux:          smoke.NewMux(),
		maxBodyBytes: 64 << 20,
		schemas:      new(mcp.SchemaCache),
		mcpHTTP:      newMCPHandler(),

		hintMinSimilarity: DefaultHintMinSimilarity,
	}
	for _, opt := range opts {
		opt(h)
	}
	h.registerRoutes()
	return h
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// Health endpoint is unauthenticated for monitoring.
	if r.URL.Path == "/v1/health" {
		h.mux.ServeHTTP(w, r)
		return
	}

	// Auth dispatch: token verifier wins over legacy single key, both opt-in.
	switch {
	case h.tokens != nil:
		auth := r.Header.Get("Authorization")
		if !strings.HasPrefix(auth, "Bearer ") {
			h.writeUnauthorized(w, r)
			return
		}
		token := strings.TrimPrefix(auth, "Bearer ")
		id, err := h.tokens.VerifyToken(r.Context(), token)
		if err != nil {
			// A verifier that could not perform the check must not be reported
			// as a rejected credential. On the OAuth path that means the
			// authorization server is unreachable, and answering 401 would send
			// every client into a reauthentication loop against a server that is
			// already struggling. The reason is deliberately not echoed: it
			// describes our infrastructure, not the caller's request.
			if errors.Is(err, ErrAuthUnavailable) {
				writeError(w, http.StatusServiceUnavailable, "authentication temporarily unavailable")
				return
			}
			h.writeUnauthorized(w, r)
			return
		}
		r = r.WithContext(WithIdentity(r.Context(), id))

	case h.apiKey != "":
		auth := r.Header.Get("Authorization")
		token := strings.TrimPrefix(auth, "Bearer ")
		// Constant-time compare to avoid leaking the configured key via timing.
		// HasPrefix is a fast structural check, not a secret-dependent branch.
		if !strings.HasPrefix(auth, "Bearer ") ||
			subtle.ConstantTimeCompare([]byte(token), []byte(h.apiKey)) != 1 {
			h.writeUnauthorized(w, r)
			return
		}
		r = r.WithContext(WithIdentity(r.Context(), Identity{Name: "legacy", Source: "legacy"}))
	}

	// Past this point the caller is authenticated, if the deployment
	// authenticates at all. Only then is the version announced: the 401s above
	// and the health probe say nothing about what is running.
	if _, ok := IdentityFromContext(r.Context()); ok && h.version != "" {
		w.Header().Set("Server", "memstored/"+h.version)
	}

	// Resolve per-request scoped store and session store at the auth boundary,
	// once, before dispatch. When the backend implements UserScoper and the
	// identity carries a non-zero UserID, every handler sees a store whose reads
	// and writes are locked to that user. A ForUser failure (user not found in
	// DB) is a 500 -- it should not happen for a valid token, and falling back to
	// another user's data is worse than an error.
	//
	// When the backend is not a UserScoper, or UserID is 0
	// (legacy single-key path), both keys are set to the handler's base stores so
	// storeFromCtx / sessionFromCtx are always total.
	id, _ := IdentityFromContext(r.Context())
	scopedStore := h.store
	if us, ok := h.store.(memstore.UserScoper); ok && id.UserID != 0 {
		s, err := us.ForUser(id.UserID)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "store scoping failed")
			return
		}
		scopedStore = s
	}
	scopedSess := h.sessionStore
	if us, ok := h.sessionStore.(memstore.SessionUserScoper); ok && id.UserID != 0 {
		s, err := us.ForUser(id.UserID)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "session store scoping failed")
			return
		}
		scopedSess = s
	}
	ctx := context.WithValue(r.Context(), scopedStoreKey{}, scopedStore)
	ctx = context.WithValue(ctx, scopedSessionKey{}, scopedSess)
	r = r.WithContext(ctx)

	if r.Body != nil {
		r.Body = http.MaxBytesReader(w, r.Body, h.maxBodyBytes)
	}
	h.mux.ServeHTTP(w, r)
}

// registerRoutes wires every API route into the mux and records a smoke
// RouteSpec for each. The specs drive two checks:
//
//   - a coverage gate (TestSmokeManifestCoverage) that fails when a route is
//     added without enough metadata to probe it (a path param with no example,
//     and no skip); and
//   - an in-process probe (TestSmokeProbeReadRoutes) that exercises every
//     read route against a live handler.
//
// Conventions: GET reads carry Example values for their path params (the probe
// seeds matching fixtures with id 1). State-changing routes are marked Write()
// -- recorded as mutating and skipped, so reads-only probes never fire them and
// the gate treats them as intentional. POST-shaped reads that need a JSON body
// (search, exists, recall, generate) are Skipped with a reason until phase-2
// body probes exist. GET /v1/context/hints needs a query param the path-based
// prober can't supply, so it is skipped too.
// Every route below states the scope it requires. The scope is declared here,
// beside the route, rather than in a lookup table elsewhere: a table has to
// re-derive which pattern matched, which duplicates the mux's routing and rots
// silently when a path changes. See scopes.go for what each scope implies.
func (h *Handler) registerRoutes() {
	// Health is unauthenticated (ServeHTTP short-circuits it) and so unscoped.
	h.mux.HandleFunc("GET /v1/health", h.handleHealth)

	// Whoami is authenticated but unscoped: asking what you may do is not a
	// privileged act, and requiring read would leave an ingest-only token
	// unable to discover its own capabilities. See whoami.go.
	h.mux.HandleFunc("GET /v1/whoami", h.handleWhoAmI)

	// The MCP surface. It carries no /v1 prefix: MCP versions itself, through
	// the protocol-version header its own spec defines, and a second version
	// number in the path would only be able to disagree with it.
	//
	// No requireScope wrapper either -- one route serves every tool, so the
	// entitlement decides which server gets built rather than whether this
	// handler runs. handleMCP makes that decision before parsing the body.
	h.mux.HandleFunc("POST /mcp", h.handleMCP, smoke.Skip("MCP JSON-RPC; needs a protocol body, not a path probe"))

	h.mux.HandleFunc("POST /v1/facts", h.requireScope(ScopeWrite, h.handleInsert), smoke.Write())
	h.mux.HandleFunc("GET /v1/facts/{id}", h.requireScope(ScopeRead, h.handleGet), smoke.Example("id", "1"))
	h.mux.HandleFunc("GET /v1/facts", h.requireScope(ScopeRead, h.handleList))
	h.mux.HandleFunc("POST /v1/tasks/select", h.requireScope(ScopeRead, h.handleTaskSelect), smoke.Skip("POST read; needs a JSON body (phase 2)"))
	h.mux.HandleFunc("DELETE /v1/facts/{id}", h.requireScope(ScopeWrite, h.handleDelete), smoke.Write())
	h.mux.HandleFunc("PATCH /v1/facts/{id}/metadata", h.requireScope(ScopeWrite, h.handleUpdateMetadata), smoke.Write())
	h.mux.HandleFunc("POST /v1/facts/{id}/supersede", h.requireScope(ScopeWrite, h.handleSupersede), smoke.Write())
	h.mux.HandleFunc("POST /v1/facts/{id}/confirm", h.requireScope(ScopeWrite, h.handleConfirm), smoke.Write())
	h.mux.HandleFunc("POST /v1/facts/touch", h.requireScope(ScopeWrite, h.handleTouch), smoke.Write())
	h.mux.HandleFunc("POST /v1/facts/exists", h.requireScope(ScopeRead, h.handleExists), smoke.Skip("POST read; needs a JSON body (phase 2)"))
	h.mux.HandleFunc("GET /v1/facts/count", h.requireScope(ScopeRead, h.handleActiveCount))
	h.mux.HandleFunc("GET /v1/facts/breakdown", h.requireScope(ScopeRead, h.handleBreakdown))
	h.mux.HandleFunc("GET /v1/facts/{id}/history", h.requireScope(ScopeRead, h.handleHistoryByID), smoke.Example("id", "1"))
	h.mux.HandleFunc("GET /v1/history/{subject}", h.requireScope(ScopeRead, h.handleHistoryBySubject), smoke.Example("subject", "smoke"))

	h.mux.HandleFunc("POST /v1/search", h.requireScope(ScopeRead, h.handleSearch), smoke.Skip("POST read; needs a JSON body (phase 2)"))
	h.mux.HandleFunc("POST /v1/search/fts", h.requireScope(ScopeRead, h.handleSearchFTS), smoke.Skip("POST read; needs a JSON body (phase 2)"))

	h.mux.HandleFunc("GET /v1/subsystems", h.requireScope(ScopeRead, h.handleListSubsystems))

	h.mux.HandleFunc("POST /v1/links", h.requireScope(ScopeWrite, h.handleLinkFacts), smoke.Write())
	h.mux.HandleFunc("GET /v1/links/{id}", h.requireScope(ScopeRead, h.handleGetLink), smoke.Example("id", "1"))
	h.mux.HandleFunc("GET /v1/facts/{id}/links", h.requireScope(ScopeRead, h.handleGetLinks), smoke.Example("id", "1"))
	h.mux.HandleFunc("PATCH /v1/links/{id}", h.requireScope(ScopeWrite, h.handleUpdateLink), smoke.Write())
	h.mux.HandleFunc("DELETE /v1/links/{id}", h.requireScope(ScopeWrite, h.handleDeleteLink), smoke.Write())

	h.mux.HandleFunc("POST /v1/generate", h.requireScope(ScopeRead, h.handleGenerate), smoke.Skip("calls the LLM; needs a JSON body (phase 2)"))
	h.mux.HandleFunc("POST /v1/generate/json", h.requireScope(ScopeRead, h.handleGenerateJSON), smoke.Skip("calls the LLM; needs a JSON body (phase 2)"))

	h.mux.HandleFunc("POST /v1/recall", h.requireScope(ScopeRead, h.handleRecall), smoke.Skip("POST read; needs a JSON body (phase 2)"))
	h.mux.HandleFunc("POST /v1/context/touch", h.requireScope(ScopeWrite, h.handleContextTouch), smoke.Write())

	h.mux.HandleFunc("POST /v1/sessions/hook", h.requireScope(ScopeWrite, h.handleSessionHook), smoke.Write())
	h.mux.HandleFunc("POST /v1/sessions/transcript", h.requireScope(ScopeWrite, h.handleSessionTranscript), smoke.Write())
	h.mux.HandleFunc("PUT /v1/sessions/{id}/raw", h.requireScope(ScopeWrite, h.handleSessionRaw), smoke.Write())
	h.mux.HandleFunc("POST /v1/sessions/archive/backfill", h.requireScope(ScopeWrite, h.handleSessionArchiveBackfill), smoke.Write())

	h.mux.HandleFunc("POST /v1/documents/sync", h.requireScope(ScopeIngest, h.handleDocumentSync), smoke.Write())
	h.mux.HandleFunc("POST /v1/documents", h.requireScope(ScopeIngest, h.handleDocumentUpload), smoke.Write())
	h.mux.HandleFunc("POST /v1/documents/search", h.requireScope(ScopeRead, h.handleDocumentSearch), smoke.Skip("POST read; needs a JSON body (phase 2)"))

	h.mux.HandleFunc("POST /v1/context/hints", h.requireScope(ScopeWrite, h.handleStoreHint), smoke.Write())
	h.mux.HandleFunc("GET /v1/context/hints", h.requireScope(ScopeRead, h.handleGetHints), smoke.Skip("needs a session_id or cwd query param; not path-probeable"))
	h.mux.HandleFunc("GET /v1/context/hints/render", h.requireScope(ScopeRead, h.handleRenderHints), smoke.Skip("needs a session_id or cwd query param; not path-probeable"))
	h.mux.HandleFunc("POST /v1/context/hints/render", h.requireScope(ScopeRead, h.handleRenderHintsForPrompt), smoke.Skip("POST read; needs a JSON body (phase 2)"))
	h.mux.HandleFunc("POST /v1/context/hints/{id}/consume", h.requireScope(ScopeWrite, h.handleConsumeHint), smoke.Write())
	h.mux.HandleFunc("POST /v1/context/injections", h.requireScope(ScopeWrite, h.handleRecordInjection), smoke.Write())
	h.mux.HandleFunc("POST /v1/context/injections/claim", h.requireScope(ScopeWrite, h.handleClaimInjections), smoke.Write())
	h.mux.HandleFunc("POST /v1/context/feedback", h.requireScope(ScopeWrite, h.handleRecordFeedback), smoke.Write())
	h.mux.HandleFunc("POST /v1/context/backfill-feedback", h.requireScope(ScopeWrite, h.handleBackfillFeedback), smoke.Write())
	h.mux.HandleFunc("POST /v1/citations/backfill", h.requireScope(ScopeWrite, h.handleCitationBackfill), smoke.Write())
}

// Manifest returns the smoke route manifest recorded at registration time:
// every route the handler serves, with its probe metadata and completeness.
// It feeds the coverage gate and the in-process probe.
func (h *Handler) Manifest() smoke.Manifest {
	return h.mux.Registry().Manifest()
}

// --- Health ---

func (h *Handler) handleHealth(w http.ResponseWriter, r *http.Request) {
	count, err := storeFromCtx(r.Context(), h.store).ActiveCount(r.Context())
	if err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{
			"status": "unhealthy",
			"error":  err.Error(),
		})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"status": "healthy",
		"facts":  count,
	})
}

// --- Fact CRUD ---

func (h *Handler) handleInsert(w http.ResponseWriter, r *http.Request) {
	var input struct {
		Content   string         `json:"content"`
		Subject   string         `json:"subject"`
		Category  string         `json:"category"`
		Kind      string         `json:"kind"`
		Subsystem string         `json:"subsystem"`
		Metadata  map[string]any `json:"metadata"`
		// Optional. Set by an import carrying facts over from another
		// store so their history is not rewritten to the day they moved;
		// absent, the store stamps now.
		CreatedAt *time.Time `json:"created_at"`
	}
	if !readJSON(r, w, &input) {
		return
	}
	if input.Content == "" || input.Subject == "" {
		writeError(w, http.StatusBadRequest, "content and subject are required")
		return
	}

	f := memstore.Fact{
		Content:   input.Content,
		Subject:   input.Subject,
		Category:  input.Category,
		Kind:      input.Kind,
		Subsystem: input.Subsystem,
	}
	if input.CreatedAt != nil {
		f.CreatedAt = input.CreatedAt.UTC()
	}
	if input.Metadata != nil {
		raw, _ := json.Marshal(input.Metadata)
		f.Metadata = raw
	}

	id, err := storeFromCtx(r.Context(), h.store).Insert(r.Context(), f)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"id": id})
}

func (h *Handler) handleGet(w http.ResponseWriter, r *http.Request) {
	id, ok := pathInt64(r, w, "id")
	if !ok {
		return
	}
	f, err := storeFromCtx(r.Context(), h.store).Get(r.Context(), id)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if f == nil {
		writeError(w, http.StatusNotFound, "fact not found")
		return
	}
	writeJSON(w, http.StatusOK, f)
}

// handleTaskSelect returns the few pending tasks a session should see first
// (see memstore.TaskSelector) and how many were eligible, so the caller can
// present them as a selection rather than the whole list.
func (h *Handler) handleTaskSelect(w http.ResponseWriter, r *http.Request) {
	var req memstore.TaskSelectRequest
	if !readJSON(r, w, &req) {
		return
	}
	if req.Limit < 0 {
		writeError(w, http.StatusBadRequest, "limit must not be negative")
		return
	}
	if req.Project == "" && req.CWD != "" {
		// The daemon has no view of the client's filesystem, so this is the
		// directory's basename at best; clients that can resolve the repo
		// root send project themselves.
		req.Project = memstore.ProjectNameFromCWD(req.CWD)
	}
	store := storeFromCtx(r.Context(), h.store)
	tasks, err := store.List(r.Context(), memstore.QueryOpts{OnlyActive: true, MetadataFilters: req.TaskFilters()})
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	tc := memstore.TaskContext{CWD: req.CWD, Project: req.Project, Aliases: req.Aliases, Limit: req.Limit}
	if req.ProjectOnly {
		tasks = memstore.FilterTasksByProject(tasks, tc)
	}
	sel, name := h.taskSelector, h.taskSelectorName
	if sel == nil {
		sel, name = memstore.HeuristicSelector{}, memstore.TaskSelectorHeuristic
	}
	chosen, err := sel.SelectTasks(r.Context(), tasks, tc)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if chosen == nil {
		chosen = []memstore.Fact{}
	}
	h.recordTaskSelection(r, req, chosen, len(tasks), name)
	writeJSON(w, http.StatusOK, memstore.TaskSelectResponse{Tasks: chosen, Total: len(tasks), Selector: name, ProjectOnly: req.ProjectOnly})
}

// recordTaskSelection logs what the selector chose, so whether the same few
// tasks hold the slots session after session is a query rather than a guess.
// Best-effort throughout: a store that keeps no selection log, or a write
// that fails, must not cost the caller its tasks.
func (h *Handler) recordTaskSelection(r *http.Request, req memstore.TaskSelectRequest, chosen []memstore.Fact, eligible int, selector string) {
	rec, ok := sessionFromCtx(r.Context(), h.sessionStore).(memstore.TaskSelectionRecorder)
	if !ok {
		return
	}
	ids := make([]int64, len(chosen))
	for i, f := range chosen {
		ids[i] = f.ID
	}
	sel := memstore.TaskSelection{
		CWD: req.CWD, Project: req.Project, Selector: selector,
		Eligible: eligible, TaskIDs: ids,
	}
	if err := rec.RecordTaskSelection(r.Context(), sel); err != nil {
		h.log().Error("task select: recording the selection failed", "err", err)
	}
}

func (h *Handler) handleList(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	opts := memstore.QueryOpts{
		Subject:    q.Get("subject"),
		Category:   q.Get("category"),
		Kind:       q.Get("kind"),
		Subsystem:  q.Get("subsystem"),
		OnlyActive: q.Get("active") != "false",
	}
	if v := q.Get("limit"); v != "" {
		n, _ := strconv.Atoi(v)
		opts.Limit = n
	}
	sort, err := paging.ParseSort(r, paging.Sort{Key: "id"}, memstore.ListSortKeys()...)
	if err != nil {
		writeError(w, http.StatusBadRequest, `invalid sort or dir: sort is one of `+
			strings.Join(memstore.ListSortKeys(), ", ")+`; dir is "asc" or "desc"`)
		return
	}
	opts.SortKey, opts.SortDesc = sort.Key, sort.Desc
	if kinds, ok := q["exclude_kind"]; ok {
		if slices.Contains(kinds, "") {
			writeError(w, http.StatusBadRequest, "invalid exclude_kind: empty value")
			return
		}
		opts.ExcludeKinds = kinds
	}
	paged := q.Has("size")
	if paged && q.Has("limit") {
		writeError(w, http.StatusBadRequest, "limit and size are two ways to ask for a page: send one")
		return
	}
	pp := paging.ParseParams(r, listDefaultPageSize, listMaxPageSize)
	opts.Offset = pp.Offset
	if v := q.Get("metadata_filters"); v != "" {
		if err := json.Unmarshal([]byte(v), &opts.MetadataFilters); err != nil {
			writeError(w, http.StatusBadRequest, "invalid metadata_filters: "+err.Error())
			return
		}
	}
	if v := q.Get("ids"); v != "" {
		for part := range strings.SplitSeq(v, ",") {
			n, err := strconv.ParseInt(strings.TrimSpace(part), 10, 64)
			if err != nil {
				writeError(w, http.StatusBadRequest, "invalid ids: "+err.Error())
				return
			}
			opts.IDs = append(opts.IDs, n)
		}
	}
	if v := q.Get("created_after"); v != "" {
		t, err := time.Parse(time.RFC3339, v)
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid created_after: "+err.Error())
			return
		}
		opts.CreatedAfter = &t
	}
	if v := q.Get("created_before"); v != "" {
		t, err := time.Parse(time.RFC3339, v)
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid created_before: "+err.Error())
			return
		}
		opts.CreatedBefore = &t
	}

	store := storeFromCtx(r.Context(), h.store)
	if !paged {
		facts, err := store.List(r.Context(), opts)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, facts)
		return
	}

	// A request with ?size= gets one page as the shared paging envelope, with
	// the same prev/next signal in a Link header.
	page, err := paging.Paginate(pp, func(limit, offset int) ([]memstore.Fact, error) {
		o := opts
		o.Limit, o.Offset = limit, offset
		return store.List(r.Context(), o)
	})
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if link := page.LinkHeader(r.URL); link != "" {
		w.Header().Set("Link", link)
	}
	writeJSON(w, http.StatusOK, page)
}

// Page size bounds for GET /v1/facts when the request asks for a page with
// ?size=. A request without it is not paged and is bounded only by ?limit=, as
// it was before paging existed.
const (
	listDefaultPageSize = 50
	listMaxPageSize     = 200
)

func (h *Handler) handleDelete(w http.ResponseWriter, r *http.Request) {
	id, ok := pathInt64(r, w, "id")
	if !ok {
		return
	}
	if err := storeFromCtx(r.Context(), h.store).Delete(r.Context(), id); err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "deleted"})
}

func (h *Handler) handleUpdateMetadata(w http.ResponseWriter, r *http.Request) {
	id, ok := pathInt64(r, w, "id")
	if !ok {
		return
	}
	var patch map[string]any
	if !readJSON(r, w, &patch) {
		return
	}
	if err := storeFromCtx(r.Context(), h.store).UpdateMetadata(r.Context(), id, patch); err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "updated"})
}

func (h *Handler) handleSupersede(w http.ResponseWriter, r *http.Request) {
	oldID, ok := pathInt64(r, w, "id")
	if !ok {
		return
	}
	var input struct {
		NewID int64 `json:"new_id"`
	}
	if !readJSON(r, w, &input) {
		return
	}
	if input.NewID == 0 {
		writeError(w, http.StatusBadRequest, "new_id is required")
		return
	}
	if err := storeFromCtx(r.Context(), h.store).Supersede(r.Context(), oldID, input.NewID); err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "superseded"})
}

func (h *Handler) handleConfirm(w http.ResponseWriter, r *http.Request) {
	id, ok := pathInt64(r, w, "id")
	if !ok {
		return
	}
	if err := storeFromCtx(r.Context(), h.store).Confirm(r.Context(), id); err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "confirmed"})
}

func (h *Handler) handleTouch(w http.ResponseWriter, r *http.Request) {
	var input struct {
		IDs []int64 `json:"ids"`
	}
	if !readJSON(r, w, &input) {
		return
	}
	if err := storeFromCtx(r.Context(), h.store).Touch(r.Context(), input.IDs); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "touched"})
}

func (h *Handler) handleExists(w http.ResponseWriter, r *http.Request) {
	var input struct {
		Content string `json:"content"`
		Subject string `json:"subject"`
	}
	if !readJSON(r, w, &input) {
		return
	}
	exists, err := storeFromCtx(r.Context(), h.store).Exists(r.Context(), input.Content, input.Subject)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"exists": exists})
}

func (h *Handler) handleActiveCount(w http.ResponseWriter, r *http.Request) {
	count, err := storeFromCtx(r.Context(), h.store).ActiveCount(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]int64{"count": count})
}

func (h *Handler) handleBreakdown(w http.ResponseWriter, r *http.Request) {
	bd, err := storeFromCtx(r.Context(), h.store).Breakdown(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, bd)
}

// --- History ---

func (h *Handler) handleHistoryByID(w http.ResponseWriter, r *http.Request) {
	id, ok := pathInt64(r, w, "id")
	if !ok {
		return
	}
	entries, err := storeFromCtx(r.Context(), h.store).History(r.Context(), id, "")
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, entries)
}

func (h *Handler) handleHistoryBySubject(w http.ResponseWriter, r *http.Request) {
	subject := r.PathValue("subject")
	if subject == "" {
		writeError(w, http.StatusBadRequest, "subject is required")
		return
	}
	entries, err := storeFromCtx(r.Context(), h.store).History(r.Context(), 0, subject)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, entries)
}

// --- Search ---

func (h *Handler) handleSearch(w http.ResponseWriter, r *http.Request) {
	var input searchRequest
	if !readJSON(r, w, &input) {
		return
	}
	if input.Query == "" {
		writeError(w, http.StatusBadRequest, "query is required")
		return
	}
	opts := input.opts()
	// An omitted rerank_mode means the daemon's configured mode, as it does for
	// MCP memory_search; the two transports used to rank differently because
	// HTTP read the absence as off. An explicit "off" still wins.
	if strings.TrimSpace(input.RerankMode) == "" {
		opts.RerankMode = h.rerankMode
	}
	// Apply the daemon's configured candidate pool when the request didn't pick
	// one, so RERANK_CANDIDATES governs search without every client sending it.
	// A request that sets rerank_candidates still wins.
	if opts.RerankCandidates <= 0 && h.rerankPoolSize > 0 {
		opts.RerankCandidates = h.rerankPoolSize
	}
	if opts.RerankDocBytes <= 0 && h.rerankDocBytes > 0 {
		opts.RerankDocBytes = h.rerankDocBytes
	}
	// Same rule for the relevance floor, which search never applied: only recall
	// consulted the daemon's configured threshold, so search had no floor unless
	// every client sent one (#163). A request that names a threshold -- including
	// an explicit 0, meaning no floor -- still wins.
	if opts.RerankThreshold == nil && h.rerankThreshold > 0 {
		opts.RerankThreshold = &h.rerankThreshold
	}
	var stats memstore.RerankStats
	opts.RerankStats = &stats
	results, err := storeFromCtx(r.Context(), h.store).Search(r.Context(), input.Query, opts)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	// Only when the floor actually removed something: a header on every search
	// saying "dropped 0" is noise, and its absence already means the same thing.
	if stats.Dropped > 0 {
		w.Header().Set(memstore.RerankDroppedHeader, strconv.Itoa(stats.Dropped))
		w.Header().Set(memstore.RerankTopDroppedHeader, strconv.FormatFloat(stats.TopDropped, 'f', -1, 64))
	}
	writeJSON(w, http.StatusOK, results)
}

func (h *Handler) handleSearchFTS(w http.ResponseWriter, r *http.Request) {
	var input searchRequest
	if !readJSON(r, w, &input) {
		return
	}
	if input.Query == "" {
		writeError(w, http.StatusBadRequest, "query is required")
		return
	}
	results, err := storeFromCtx(r.Context(), h.store).SearchFTS(r.Context(), input.Query, input.opts())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, results)
}

type searchRequest struct {
	Query            string                    `json:"query"`
	AllNamespaces    bool                      `json:"all_namespaces"`
	Subject          string                    `json:"subject"`
	Category         string                    `json:"category"`
	Kind             string                    `json:"kind"`
	Subsystem        string                    `json:"subsystem"`
	Limit            int                       `json:"limit"`
	FTSWeight        float64                   `json:"fts_weight"`
	VecWeight        float64                   `json:"vec_weight"`
	RerankMode       string                    `json:"rerank_mode"`
	RerankThreshold  *float64                  `json:"rerank_threshold"`
	RerankCandidates int                       `json:"rerank_candidates"`
	RerankWeight     float64                   `json:"rerank_weight"`
	RerankDocBytes   int                       `json:"rerank_doc_bytes"`
	OnlyActive       bool                      `json:"only_active"`
	MetadataFilters  []memstore.MetadataFilter `json:"metadata_filters"`
	CreatedAfter     string                    `json:"created_after"`
	CreatedBefore    string                    `json:"created_before"`
}

func (s *searchRequest) opts() memstore.SearchOpts {
	o := memstore.SearchOpts{
		AllNamespaces:    s.AllNamespaces,
		Subject:          s.Subject,
		Category:         s.Category,
		Kind:             s.Kind,
		Subsystem:        s.Subsystem,
		MaxResults:       s.Limit,
		FTSWeight:        s.FTSWeight,
		VecWeight:        s.VecWeight,
		RerankThreshold:  s.RerankThreshold,
		RerankCandidates: s.RerankCandidates,
		RerankWeight:     s.RerankWeight,
		RerankDocBytes:   s.RerankDocBytes,
		OnlyActive:       s.OnlyActive,
		MetadataFilters:  s.MetadataFilters,
	}
	// Lenient: an unrecognized mode disables rerank rather than failing search.
	o.RerankMode, _ = memstore.ParseRerankMode(s.RerankMode)
	if s.CreatedAfter != "" {
		if t, err := time.Parse(time.RFC3339, s.CreatedAfter); err == nil {
			o.CreatedAfter = &t
		}
	}
	if s.CreatedBefore != "" {
		if t, err := time.Parse(time.RFC3339, s.CreatedBefore); err == nil {
			o.CreatedBefore = &t
		}
	}
	return o
}

// --- Subsystems ---

func (h *Handler) handleListSubsystems(w http.ResponseWriter, r *http.Request) {
	subject := r.URL.Query().Get("subject")
	subs, err := storeFromCtx(r.Context(), h.store).ListSubsystems(r.Context(), subject)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, subs)
}

// --- Links ---

func (h *Handler) handleLinkFacts(w http.ResponseWriter, r *http.Request) {
	var input struct {
		SourceID      int64          `json:"source_id"`
		TargetID      int64          `json:"target_id"`
		LinkType      string         `json:"link_type"`
		Bidirectional bool           `json:"bidirectional"`
		Label         string         `json:"label"`
		Metadata      map[string]any `json:"metadata"`
	}
	if !readJSON(r, w, &input) {
		return
	}
	if input.SourceID == 0 || input.TargetID == 0 {
		writeError(w, http.StatusBadRequest, "source_id and target_id are required")
		return
	}
	id, err := storeFromCtx(r.Context(), h.store).LinkFacts(r.Context(), input.SourceID, input.TargetID, input.LinkType, input.Bidirectional, input.Label, input.Metadata)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]int64{"id": id})
}

func (h *Handler) handleGetLink(w http.ResponseWriter, r *http.Request) {
	id, ok := pathInt64(r, w, "id")
	if !ok {
		return
	}
	link, err := storeFromCtx(r.Context(), h.store).GetLink(r.Context(), id)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if link == nil {
		writeError(w, http.StatusNotFound, "link not found")
		return
	}
	writeJSON(w, http.StatusOK, link)
}

func (h *Handler) handleGetLinks(w http.ResponseWriter, r *http.Request) {
	factID, ok := pathInt64(r, w, "id")
	if !ok {
		return
	}
	q := r.URL.Query()
	dir := memstore.LinkBoth
	switch q.Get("direction") {
	case "outbound":
		dir = memstore.LinkOutbound
	case "inbound":
		dir = memstore.LinkInbound
	}
	var linkTypes []string
	if v := q.Get("types"); v != "" {
		linkTypes = strings.Split(v, ",")
	}
	links, err := storeFromCtx(r.Context(), h.store).GetLinks(r.Context(), factID, dir, linkTypes...)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, links)
}

func (h *Handler) handleUpdateLink(w http.ResponseWriter, r *http.Request) {
	id, ok := pathInt64(r, w, "id")
	if !ok {
		return
	}
	var input struct {
		Label    string         `json:"label"`
		Metadata map[string]any `json:"metadata"`
	}
	if !readJSON(r, w, &input) {
		return
	}
	if err := storeFromCtx(r.Context(), h.store).UpdateLink(r.Context(), id, input.Label, input.Metadata); err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "updated"})
}

func (h *Handler) handleDeleteLink(w http.ResponseWriter, r *http.Request) {
	id, ok := pathInt64(r, w, "id")
	if !ok {
		return
	}
	if err := storeFromCtx(r.Context(), h.store).DeleteLink(r.Context(), id); err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "deleted"})
}

// --- Helpers ---

func readJSON(r *http.Request, w http.ResponseWriter, v any) bool {
	if err := json.NewDecoder(r.Body).Decode(v); err != nil {
		if _, ok := errors.AsType[*http.MaxBytesError](err); ok {
			writeError(w, http.StatusRequestEntityTooLarge, "request body too large")
			return false
		}
		writeError(w, http.StatusBadRequest, "invalid JSON: "+err.Error())
		return false
	}
	return true
}

func (h *Handler) handleGenerate(w http.ResponseWriter, r *http.Request) {
	if h.generator == nil {
		writeError(w, http.StatusServiceUnavailable, "generator not configured")
		return
	}
	var input struct {
		Prompt string `json:"prompt"`
	}
	if !readJSON(r, w, &input) {
		return
	}
	if input.Prompt == "" {
		writeError(w, http.StatusBadRequest, "prompt is required")
		return
	}
	text, err := h.generator.Generate(r.Context(), input.Prompt)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"text": text, "model": h.generator.Model()})
}

func (h *Handler) handleGenerateJSON(w http.ResponseWriter, r *http.Request) {
	if h.generator == nil {
		writeError(w, http.StatusServiceUnavailable, "generator not configured")
		return
	}
	jsonGen, ok := h.generator.(memstore.JSONGenerator)
	if !ok {
		writeError(w, http.StatusServiceUnavailable, "generator does not support JSON mode")
		return
	}
	var input struct {
		Prompt string `json:"prompt"`
	}
	if !readJSON(r, w, &input) {
		return
	}
	if input.Prompt == "" {
		writeError(w, http.StatusBadRequest, "prompt is required")
		return
	}
	text, err := jsonGen.GenerateJSON(r.Context(), input.Prompt)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"text": text, "model": h.generator.Model()})
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

// writeStoreError maps a store error to a status code. A miss is the caller
// naming a row that does not exist, which is a 404, not a server fault; the
// client turns that back into memstore.ErrNotFound so the sentinel survives the
// hop (#165). Everything else is a genuine failure.
func writeStoreError(w http.ResponseWriter, err error) {
	if errors.Is(err, memstore.ErrNotFound) {
		writeError(w, http.StatusNotFound, err.Error())
		return
	}
	writeError(w, http.StatusInternalServerError, err.Error())
}

func writeError(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]string{"error": msg})
}

func pathInt64(r *http.Request, w http.ResponseWriter, name string) (int64, bool) {
	s := r.PathValue(name)
	id, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid "+name+": "+s)
		return 0, false
	}
	return id, true
}

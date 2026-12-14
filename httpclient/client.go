// Package httpclient provides a memstore.Store implementation that talks to
// a memstored daemon over HTTP. It is the daemon-mode client for memstore-mcp
// and the CLI.
package httpclient

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/matthewjhunter/memstore"
)

const defaultTimeout = 30 * time.Second

// Client implements memstore.Store by calling the memstored HTTP API.
type Client struct {
	base    string // e.g. "http://cube:8230"
	apiKey  string
	http    *http.Client
	timeout time.Duration // default API timeout
}

// New creates a client pointing at the given memstored base URL.
// If apiKey is non-empty, it is sent as Bearer token on every request.
func New(baseURL, apiKey string) *Client {
	c, _ := NewWithOptions(baseURL, apiKey, ClientOptions{})
	return c
}

// NewWithOptions is New with TLS configuration applied. Returns an error if
// the TLS config in opts cannot be loaded (bad cert path, malformed PEM).
func NewWithOptions(baseURL, apiKey string, opts ClientOptions) (*Client, error) {
	transport, err := transportFor(opts)
	if err != nil {
		return nil, err
	}
	httpClient := &http.Client{}
	if transport != nil {
		httpClient.Transport = transport
	}
	return &Client{
		base:    strings.TrimRight(baseURL, "/"),
		apiKey:  apiKey,
		http:    httpClient,
		timeout: defaultTimeout,
	}, nil
}

func (c *Client) Insert(ctx context.Context, f memstore.Fact) (int64, error) {
	body := map[string]any{
		"content":   f.Content,
		"subject":   f.Subject,
		"category":  f.Category,
		"kind":      f.Kind,
		"subsystem": f.Subsystem,
	}
	if f.Metadata != nil {
		var m map[string]any
		json.Unmarshal(f.Metadata, &m)
		body["metadata"] = m
	}
	if !f.CreatedAt.IsZero() {
		body["created_at"] = f.CreatedAt.UTC()
	}
	var result struct {
		ID int64 `json:"id"`
	}
	if err := c.post(ctx, "/v1/facts", body, &result); err != nil {
		return 0, err
	}
	return result.ID, nil
}

func (c *Client) InsertBatch(ctx context.Context, facts []memstore.Fact) error {
	for _, f := range facts {
		if _, err := c.Insert(ctx, f); err != nil {
			return err
		}
	}
	return nil
}

func (c *Client) Get(ctx context.Context, id int64) (*memstore.Fact, error) {
	var f memstore.Fact
	err := c.get(ctx, fmt.Sprintf("/v1/facts/%d", id), &f)
	if err != nil {
		if isNotFound(err) {
			return nil, nil
		}
		return nil, err
	}
	return &f, nil
}

func (c *Client) List(ctx context.Context, opts memstore.QueryOpts) ([]memstore.Fact, error) {
	q := url.Values{}
	if opts.Subject != "" {
		q.Set("subject", opts.Subject)
	}
	if opts.Category != "" {
		q.Set("category", opts.Category)
	}
	if opts.Kind != "" {
		q.Set("kind", opts.Kind)
	}
	if opts.Subsystem != "" {
		q.Set("subsystem", opts.Subsystem)
	}
	if !opts.OnlyActive {
		q.Set("active", "false")
	}
	if opts.Limit > 0 {
		q.Set("limit", strconv.Itoa(opts.Limit))
	}
	if len(opts.MetadataFilters) > 0 {
		b, err := json.Marshal(opts.MetadataFilters)
		if err != nil {
			return nil, fmt.Errorf("httpclient: marshalling metadata filters: %w", err)
		}
		q.Set("metadata_filters", string(b))
	}
	if len(opts.IDs) > 0 {
		ids := make([]string, len(opts.IDs))
		for i, id := range opts.IDs {
			ids[i] = strconv.FormatInt(id, 10)
		}
		q.Set("ids", strings.Join(ids, ","))
	}
	if opts.CreatedAfter != nil {
		q.Set("created_after", opts.CreatedAfter.UTC().Format(time.RFC3339))
	}
	if opts.CreatedBefore != nil {
		q.Set("created_before", opts.CreatedBefore.UTC().Format(time.RFC3339))
	}
	for _, k := range opts.ExcludeKinds {
		q.Add("exclude_kind", k)
	}
	if opts.SortKey != "" {
		q.Set("sort", opts.SortKey)
	}
	if opts.SortDesc {
		q.Set("dir", "desc")
	}
	if opts.Offset < 0 {
		return nil, fmt.Errorf("httpclient: listing facts: negative offset %d", opts.Offset)
	}
	if opts.Offset > 0 {
		q.Set("offset", strconv.Itoa(opts.Offset))
	}
	var facts []memstore.Fact
	if err := c.get(ctx, "/v1/facts?"+q.Encode(), &facts); err != nil {
		return nil, err
	}
	return facts, nil
}

func (c *Client) Delete(ctx context.Context, id int64) error {
	return c.do(ctx, "DELETE", fmt.Sprintf("/v1/facts/%d", id), nil, nil)
}

func (c *Client) UpdateMetadata(ctx context.Context, id int64, patch map[string]any) error {
	return c.do(ctx, "PATCH", fmt.Sprintf("/v1/facts/%d/metadata", id), patch, nil)
}

func (c *Client) Supersede(ctx context.Context, oldID, newID int64) error {
	return c.post(ctx, fmt.Sprintf("/v1/facts/%d/supersede", oldID), map[string]any{"new_id": newID}, nil)
}

func (c *Client) Confirm(ctx context.Context, id int64) error {
	return c.post(ctx, fmt.Sprintf("/v1/facts/%d/confirm", id), nil, nil)
}

func (c *Client) Touch(ctx context.Context, ids []int64) error {
	return c.post(ctx, "/v1/facts/touch", map[string]any{"ids": ids}, nil)
}

func (c *Client) Exists(ctx context.Context, content, subject string) (bool, error) {
	var result struct {
		Exists bool `json:"exists"`
	}
	err := c.post(ctx, "/v1/facts/exists", map[string]any{"content": content, "subject": subject}, &result)
	if err != nil {
		return false, err
	}
	return result.Exists, nil
}

func (c *Client) ActiveCount(ctx context.Context) (int64, error) {
	var result struct {
		Count int64 `json:"count"`
	}
	if err := c.get(ctx, "/v1/facts/count", &result); err != nil {
		return 0, err
	}
	return result.Count, nil
}

func (c *Client) Breakdown(ctx context.Context) (memstore.FactBreakdown, error) {
	var bd memstore.FactBreakdown
	if err := c.get(ctx, "/v1/facts/breakdown", &bd); err != nil {
		return memstore.FactBreakdown{}, err
	}
	return bd, nil
}

func (c *Client) BySubject(ctx context.Context, subject string, onlyActive bool) ([]memstore.Fact, error) {
	return c.List(ctx, memstore.QueryOpts{Subject: subject, OnlyActive: onlyActive})
}

func (c *Client) History(ctx context.Context, id int64, subject string) ([]memstore.HistoryEntry, error) {
	return c.HistoryPage(ctx, id, subject, memstore.Window{})
}

func (c *Client) HistoryPage(ctx context.Context, id int64, subject string, w memstore.Window) ([]memstore.HistoryEntry, error) {
	q := url.Values{}
	if err := setWindow(q, w); err != nil {
		return nil, err
	}
	var entries []memstore.HistoryEntry
	var path string
	if id > 0 {
		path = fmt.Sprintf("/v1/facts/%d/history", id)
	} else {
		path = "/v1/history/" + url.PathEscape(subject)
	}
	if err := c.get(ctx, withQuery(path, q), &entries); err != nil {
		return nil, err
	}
	return entries, nil
}

// setWindow writes a Window as the limit and offset parameters every list
// endpoint reads. A zero field is left out, and its absence means the same.
func setWindow(q url.Values, w memstore.Window) error {
	if w.Offset < 0 {
		return fmt.Errorf("httpclient: negative offset %d", w.Offset)
	}
	if w.Limit > 0 {
		q.Set("limit", strconv.Itoa(w.Limit))
	}
	if w.Offset > 0 {
		q.Set("offset", strconv.Itoa(w.Offset))
	}
	return nil
}

// withQuery appends q to path, or returns path alone when q is empty.
func withQuery(path string, q url.Values) string {
	if len(q) == 0 {
		return path
	}
	return path + "?" + q.Encode()
}

func (c *Client) Search(ctx context.Context, query string, opts memstore.SearchOpts) ([]memstore.SearchResult, error) {
	body := searchBody(query, opts)
	var results []memstore.SearchResult
	var hdr http.Header
	if err := c.doWithRetryCapturing(ctx, "POST", "/v1/search", body, &results, &hdr); err != nil {
		return nil, err
	}
	// The floor runs daemon-side, so its telemetry only reaches the caller by
	// coming back over the wire. A daemon too old to send the headers leaves the
	// stats zeroed, which reads as "dropped nothing" -- honest, since this
	// client cannot know otherwise.
	if opts.RerankStats != nil {
		if n, err := strconv.Atoi(hdr.Get(memstore.RerankDroppedHeader)); err == nil {
			opts.RerankStats.Dropped = n
		}
		if f, err := strconv.ParseFloat(hdr.Get(memstore.RerankTopDroppedHeader), 64); err == nil {
			opts.RerankStats.TopDropped = f
		}
	}
	return results, nil
}

func (c *Client) SearchBatch(ctx context.Context, queries []string, opts memstore.SearchOpts) ([][]memstore.SearchResult, error) {
	results := make([][]memstore.SearchResult, len(queries))
	for i, q := range queries {
		r, err := c.Search(ctx, q, opts)
		if err != nil {
			return nil, err
		}
		results[i] = r
	}
	return results, nil
}

func (c *Client) SearchFTS(ctx context.Context, query string, opts memstore.SearchOpts) ([]memstore.SearchResult, error) {
	body := searchBody(query, opts)
	var results []memstore.SearchResult
	if err := c.post(ctx, "/v1/search/fts", body, &results); err != nil {
		return nil, err
	}
	return results, nil
}

// SelectTasks asks the daemon for the pending tasks a session should see
// first, under its configured selection policy. The response says how many
// tasks were eligible so the caller can label the result as a selection.
func (c *Client) SelectTasks(ctx context.Context, req memstore.TaskSelectRequest) (memstore.TaskSelectResponse, error) {
	var out memstore.TaskSelectResponse
	if err := c.post(ctx, "/v1/tasks/select", req, &out); err != nil {
		return memstore.TaskSelectResponse{}, err
	}
	return out, nil
}

// WhoAmI reports what the client's credential may do, as computed by the
// daemon. Callers should read the Allows field rather than Scopes: the
// implication rules live server-side precisely so a client does not
// reimplement them.
//
// A daemon predating the endpoint returns 404, which surfaces as an error.
// Callers that use this to shape optional behaviour should treat any error as
// "unknown" and fall back to their configured default, not as "no permissions"
// -- a network blip must not silently strip capability.
func (c *Client) WhoAmI(ctx context.Context) (memstore.WhoAmIResponse, error) {
	var out memstore.WhoAmIResponse
	if err := c.get(ctx, "/v1/whoami", &out); err != nil {
		return memstore.WhoAmIResponse{}, err
	}
	return out, nil
}

func (c *Client) ListSubsystems(ctx context.Context, subject string) ([]string, error) {
	return c.SubsystemsPage(ctx, subject, memstore.Window{})
}

func (c *Client) SubsystemsPage(ctx context.Context, subject string, w memstore.Window) ([]string, error) {
	q := url.Values{}
	if subject != "" {
		q.Set("subject", subject)
	}
	if err := setWindow(q, w); err != nil {
		return nil, err
	}
	var subs []string
	if err := c.get(ctx, withQuery("/v1/subsystems", q), &subs); err != nil {
		return nil, err
	}
	return subs, nil
}

// Embedding methods are no-ops on the client -- the daemon handles embeddings.

func (c *Client) NeedingEmbedding(_ context.Context, _ int) ([]memstore.Fact, error) {
	return nil, nil
}

func (c *Client) SetEmbedding(_ context.Context, _ int64, _ []float32) error {
	return nil
}

func (c *Client) SetFactVectors(_ context.Context, _ int64, _ memstore.FactVectors) error {
	return nil
}

func (c *Client) FactChunks(_ context.Context, _ int64) ([]memstore.FactChunk, error) {
	return nil, nil
}

func (c *Client) MarkEmbedFailed(_ context.Context, _ int64, _ string) error {
	return nil
}

func (c *Client) EmbedFacts(_ context.Context, _ int) (int, error) {
	return 0, nil
}

// --- Links ---

func (c *Client) LinkFacts(ctx context.Context, sourceID, targetID int64, linkType string, bidirectional bool, label string, metadata map[string]any) (int64, error) {
	body := map[string]any{
		"source_id":     sourceID,
		"target_id":     targetID,
		"link_type":     linkType,
		"bidirectional": bidirectional,
		"label":         label,
		"metadata":      metadata,
	}
	var result struct {
		ID int64 `json:"id"`
	}
	if err := c.post(ctx, "/v1/links", body, &result); err != nil {
		return 0, err
	}
	return result.ID, nil
}

func (c *Client) GetLink(ctx context.Context, linkID int64) (*memstore.Link, error) {
	var link memstore.Link
	if err := c.get(ctx, fmt.Sprintf("/v1/links/%d", linkID), &link); err != nil {
		if isNotFound(err) {
			return nil, nil
		}
		return nil, err
	}
	return &link, nil
}

func (c *Client) GetLinks(ctx context.Context, factID int64, direction memstore.LinkDirection, linkTypes ...string) ([]memstore.Link, error) {
	return c.LinksPage(ctx, factID, direction, memstore.Window{}, linkTypes...)
}

func (c *Client) LinksPage(ctx context.Context, factID int64, direction memstore.LinkDirection, w memstore.Window, linkTypes ...string) ([]memstore.Link, error) {
	q := url.Values{}
	if err := setWindow(q, w); err != nil {
		return nil, err
	}
	switch direction {
	case memstore.LinkOutbound:
		q.Set("direction", "outbound")
	case memstore.LinkInbound:
		q.Set("direction", "inbound")
	}
	if len(linkTypes) > 0 {
		q.Set("types", strings.Join(linkTypes, ","))
	}
	var links []memstore.Link
	if err := c.get(ctx, fmt.Sprintf("/v1/facts/%d/links?%s", factID, q.Encode()), &links); err != nil {
		return nil, err
	}
	return links, nil
}

func (c *Client) UpdateLink(ctx context.Context, linkID int64, label string, metadata map[string]any) error {
	return c.do(ctx, "PATCH", fmt.Sprintf("/v1/links/%d", linkID), map[string]any{
		"label":    label,
		"metadata": metadata,
	}, nil)
}

func (c *Client) DeleteLink(ctx context.Context, linkID int64) error {
	return c.do(ctx, "DELETE", fmt.Sprintf("/v1/links/%d", linkID), nil, nil)
}

// GetPendingHints returns unconsumed context hints matching sessionID or cwd (OR semantics).
// Either may be empty; pass both for maximum coverage.
func (c *Client) GetPendingHints(ctx context.Context, sessionID, cwd string) ([]memstore.ContextHint, error) {
	return c.PendingHintsPage(ctx, sessionID, cwd, memstore.Window{})
}

func (c *Client) PendingHintsPage(ctx context.Context, sessionID, cwd string, w memstore.Window) ([]memstore.ContextHint, error) {
	var hints []memstore.ContextHint
	q := url.Values{}
	if err := setWindow(q, w); err != nil {
		return nil, err
	}
	if sessionID != "" {
		q.Set("session_id", sessionID)
	}
	if cwd != "" {
		q.Set("cwd", cwd)
	}
	if err := c.get(ctx, "/v1/context/hints?"+q.Encode(), &hints); err != nil {
		return nil, err
	}
	return hints, nil
}

// MarkHintConsumed marks a context hint as consumed so it is not re-injected.
func (c *Client) MarkHintConsumed(ctx context.Context, hintID int64) error {
	return c.post(ctx, fmt.Sprintf("/v1/context/hints/%d/consume", hintID), nil, nil)
}

// RecordInjection records that a ref was injected into a session (dedup log).
// rank is the 0-based position of the item in the candidate list; -1 if unknown.
func (c *Client) RecordInjection(ctx context.Context, sessionID, refID, refType string, rank int) error {
	return c.post(ctx, "/v1/context/injections", map[string]any{
		"session_id": sessionID,
		"ref_id":     refID,
		"ref_type":   refType,
		"rank":       rank,
	}, nil)
}

// ClaimInjections records the refs one channel showed a session and returns
// those new to it. A daemon older than the endpoint answers 404.
func (c *Client) ClaimInjections(ctx context.Context, sessionID, channel, refType string, refIDs []string) ([]string, error) {
	var out struct {
		New []string `json:"new"`
	}
	if err := c.post(ctx, "/v1/context/injections/claim", map[string]any{
		"session_id": sessionID,
		"channel":    channel,
		"ref_type":   refType,
		"ref_ids":    refIDs,
	}, &out); err != nil {
		return nil, err
	}
	return out.New, nil
}

// RecordFeedback posts context feedback to the daemon. Implements the minimal
// subset of memstore.SessionStore needed by memstore-mcp for memory_rate_context.
func (c *Client) RecordFeedback(ctx context.Context, fb memstore.ContextFeedback) error {
	return c.post(ctx, "/v1/context/feedback", map[string]any{
		"ref_id":     fb.RefID,
		"ref_type":   fb.RefType,
		"session_id": fb.SessionID,
		"score":      fb.Score,
		"reason":     fb.Reason,
	}, nil)
}

// PostSessionHook forwards a raw Claude Code Stop hook payload to the daemon.
func (c *Client) PostSessionHook(ctx context.Context, rawPayload json.RawMessage) error {
	return c.do(ctx, "POST", "/v1/sessions/hook", rawPayload, nil)
}

// PostHint stores a context hint on the daemon. Used by the Stop hook to
// emit a "store your decisions" nudge after a session crosses a turn
// threshold without storing anything.
func (c *Client) PostHint(ctx context.Context, hint memstore.ContextHint) error {
	body := map[string]any{
		"session_id":       hint.SessionID,
		"cwd":              hint.CWD,
		"turn_index":       hint.TurnIndex,
		"hint_text":        hint.HintText,
		"ref_ids":          hint.RefIDs,
		"retrieved_ids":    hint.RetrievedIDs,
		"candidate_scores": hint.CandidateScores,
		"search_query":     hint.SearchQuery,
		"ranker_version":   hint.RankerVersion,
		"relevance":        hint.Relevance,
		"desirability":     hint.Desirability,
	}
	return c.post(ctx, "/v1/context/hints", body, nil)
}

// PostSessionTranscript forwards a JSONL session transcript to the daemon.
// persona is the OS-level user who ran the session; the daemon uses it as
// the subject for user/preference-scoped session summaries. Pass an empty
// string to let the daemon fall back to its routing default.
func (c *Client) PostSessionTranscript(ctx context.Context, sessionID, cwd, persona, content string) error {
	return c.post(ctx, "/v1/sessions/transcript", map[string]any{
		"session_id": sessionID,
		"cwd":        cwd,
		"persona":    persona,
		"content":    content,
	}, nil)
}

// PutSessionRaw uploads a session's whole raw transcript for the daemon to
// keep (PUT /v1/sessions/{id}/raw). raw is the transcript as it is on disk;
// it is gzip-compressed here and sent as the request body.
//
// A daemon that predates the route answers 404 or 405, and one with no
// transcript directory answers 501; RawUploadUnsupported tells those apart
// from a failure, so a caller can fall back to PostSessionTranscript.
func (c *Client) PutSessionRaw(ctx context.Context, sessionID, cwd, persona string, raw []byte) error {
	var body bytes.Buffer
	zw := gzip.NewWriter(&body)
	if _, err := zw.Write(raw); err != nil {
		return fmt.Errorf("compress transcript: %w", err)
	}
	if err := zw.Close(); err != nil {
		return fmt.Errorf("compress transcript: %w", err)
	}
	q := url.Values{}
	if cwd != "" {
		q.Set("cwd", cwd)
	}
	if persona != "" {
		q.Set("persona", persona)
	}
	target := c.base + "/v1/sessions/" + url.PathEscape(sessionID) + "/raw"
	if len(q) > 0 {
		target += "?" + q.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, target, &body)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/gzip")
	if c.apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+c.apiKey)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("memstored request failed: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		var apiErr struct {
			Error string `json:"error"`
		}
		_ = json.NewDecoder(resp.Body).Decode(&apiErr)
		return &HTTPError{Code: resp.StatusCode, Message: apiErr.Error}
	}
	return nil
}

// RawUploadUnsupported reports whether err from PutSessionRaw means the
// daemon does not take raw transcripts at all, as opposed to having refused
// or failed this one.
func RawUploadUnsupported(err error) bool {
	he, ok := errors.AsType[*HTTPError](err)
	if !ok {
		return false
	}
	switch he.Code {
	case http.StatusNotFound, http.StatusMethodNotAllowed, http.StatusNotImplemented:
		return true
	}
	return false
}

// BackfillFeedbackResult mirrors httpapi.BackfillResult.
type BackfillFeedbackResult struct {
	Sessions int `json:"sessions"`
	Rated    int `json:"rated"`
	Errors   int `json:"errors"`
}

// BackfillFeedback triggers a full backfill of fact feedback scores on the daemon.
func (c *Client) BackfillFeedback(ctx context.Context) (*BackfillFeedbackResult, error) {
	var result BackfillFeedbackResult
	if err := c.post(ctx, "/v1/context/backfill-feedback", nil, &result); err != nil {
		return nil, err
	}
	return &result, nil
}

// BackfillCitationsResult mirrors the daemon's citation backfill report.
type BackfillCitationsResult struct {
	Sessions int `json:"sessions"`
	Found    int `json:"found"`
	Recorded int `json:"recorded"`
	Rejected int `json:"rejected"`
}

// BackfillCitations asks the daemon to record the [fact N] citations already in
// the caller's session history.
func (c *Client) BackfillCitations(ctx context.Context) (*BackfillCitationsResult, error) {
	var result BackfillCitationsResult
	if err := c.post(ctx, "/v1/citations/backfill", nil, &result); err != nil {
		return nil, err
	}
	return &result, nil
}

// BackfillSessionArchiveResult mirrors the daemon's archive backfill result.
type BackfillSessionArchiveResult struct {
	Sessions    int  `json:"sessions"`
	Compacted   int  `json:"compacted"`
	Compactions int  `json:"compactions"`
	Written     int  `json:"written"`
	Screened    int  `json:"screened"`
	Errors      int  `json:"errors"`
	DryRun      bool `json:"dry_run"`
}

// BackfillSessionArchive asks the daemon to record sessions and compaction
// summaries for the caller's sessions that it holds as text only. With dryRun
// it counts and writes nothing.
func (c *Client) BackfillSessionArchive(ctx context.Context, dryRun bool) (*BackfillSessionArchiveResult, error) {
	var result BackfillSessionArchiveResult
	if err := c.do(ctx, "POST", "/v1/sessions/archive/backfill", map[string]any{"dry_run": dryRun}, &result); err != nil {
		return nil, err
	}
	return &result, nil
}

// Close is a no-op for the HTTP client -- there is no local resource to release.
func (c *Client) Close() error { return nil }

// --- HTTP helpers ---

func (c *Client) get(ctx context.Context, path string, result any) error {
	return c.doWithRetry(ctx, "GET", path, nil, result)
}

func (c *Client) post(ctx context.Context, path string, body, result any) error {
	return c.doWithRetry(ctx, "POST", path, body, result)
}

// doWithRetry wraps do with exponential backoff for transient errors.
// Retries on timeouts, connection errors, and 429/502/503/504 responses.
// Non-retryable errors (other 4xx, context cancellation) return immediately.
func (c *Client) doWithRetry(ctx context.Context, method, path string, body, result any) error {
	return c.doWithRetryCapturing(ctx, method, path, body, result, nil)
}

func (c *Client) doWithRetryCapturing(ctx context.Context, method, path string, body, result any, respHdr *http.Header) error {
	const maxAttempts = 4
	backoff := 500 * time.Millisecond

	for attempt := range maxAttempts {
		err := c.doCapturing(ctx, method, path, body, result, respHdr)
		if err == nil {
			return nil
		}
		if !isRetryable(err) || attempt == maxAttempts-1 {
			return err
		}
		jitter := time.Duration(rand.Int64N(int64(backoff) / 2))
		t := time.NewTimer(backoff + jitter)
		select {
		case <-ctx.Done():
			t.Stop()
			return ctx.Err()
		case <-t.C:
		}
		backoff = min(backoff*2, 10*time.Second)
	}
	return nil // unreachable
}

// isRetryable returns true for transient errors worth retrying.
func isRetryable(err error) bool {
	// Context cancellation is not retryable.
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	// HTTP status codes: retry on 429 and server errors 502-504.
	if he, ok := errors.AsType[*HTTPError](err); ok {
		switch he.Code {
		case http.StatusTooManyRequests,
			http.StatusBadGateway,
			http.StatusServiceUnavailable,
			http.StatusGatewayTimeout:
			return true
		default:
			return false
		}
	}
	// Network errors (connection refused, timeout, etc.) are retryable.
	return true
}

func (c *Client) do(ctx context.Context, method, path string, body, result any) error {
	return c.doCapturing(ctx, method, path, body, result, nil)
}

// doCapturing is do with access to the response headers. Search reads the
// relevance-floor telemetry from them: the count rides in headers rather than
// the body because /v1/search is a documented public surface that returns a
// bare JSON array, and wrapping it in an envelope to carry two numbers would
// break every existing consumer (#170).
func (c *Client) doCapturing(ctx context.Context, method, path string, body, result any, respHdr *http.Header) error {
	// Apply a default timeout if the caller hasn't set one.
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, c.timeout)
		defer cancel()
	}
	var r io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return fmt.Errorf("marshal request: %w", err)
		}
		r = bytes.NewReader(b)
	}

	req, err := http.NewRequestWithContext(ctx, method, c.base+path, r)
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+c.apiKey)
	}

	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("memstored request failed: %w", err)
	}
	defer resp.Body.Close()

	if respHdr != nil {
		*respHdr = resp.Header
	}

	if resp.StatusCode >= 400 {
		var apiErr struct {
			Error string `json:"error"`
		}
		json.NewDecoder(resp.Body).Decode(&apiErr)
		return &HTTPError{Code: resp.StatusCode, Message: apiErr.Error}
	}

	if result != nil {
		if err := json.NewDecoder(resp.Body).Decode(result); err != nil {
			return fmt.Errorf("decode response: %w", err)
		}
	}
	return nil
}

func searchBody(query string, opts memstore.SearchOpts) map[string]any {
	body := map[string]any{"query": query}
	if opts.AllNamespaces {
		body["all_namespaces"] = true
	}
	if opts.Subject != "" {
		body["subject"] = opts.Subject
	}
	if opts.Category != "" {
		body["category"] = opts.Category
	}
	if opts.Kind != "" {
		body["kind"] = opts.Kind
	}
	if opts.Subsystem != "" {
		body["subsystem"] = opts.Subsystem
	}
	if opts.MaxResults > 0 {
		body["limit"] = opts.MaxResults
	}
	if opts.FTSWeight > 0 {
		body["fts_weight"] = opts.FTSWeight
	}
	if opts.VecWeight > 0 {
		body["vec_weight"] = opts.VecWeight
	}
	if opts.RerankMode.Enabled() {
		body["rerank_mode"] = string(opts.RerankMode)
	}
	// Sent whenever the caller set one, zero included: a zero threshold is an
	// explicit "no floor", and omitting it is what tells the daemon to apply its
	// own. Gating on > 0 collapsed those two (#163).
	if opts.RerankThreshold != nil {
		body["rerank_threshold"] = *opts.RerankThreshold
	}
	if opts.RerankCandidates > 0 {
		body["rerank_candidates"] = opts.RerankCandidates
	}
	if opts.RerankWeight > 0 {
		body["rerank_weight"] = opts.RerankWeight
	}
	if opts.RerankDocBytes > 0 {
		body["rerank_doc_bytes"] = opts.RerankDocBytes
	}
	if opts.OnlyActive {
		body["only_active"] = true
	}
	if len(opts.MetadataFilters) > 0 {
		body["metadata_filters"] = opts.MetadataFilters
	}
	if opts.CreatedAfter != nil {
		body["created_after"] = opts.CreatedAfter.UTC().Format(time.RFC3339)
	}
	if opts.CreatedBefore != nil {
		body["created_before"] = opts.CreatedBefore.UTC().Format(time.RFC3339)
	}
	return body
}

// HTTPError represents an error response from the daemon.
type HTTPError struct {
	Code    int
	Message string
}

func (e *HTTPError) Error() string {
	return fmt.Sprintf("memstored %d: %s", e.Code, e.Message)
}

// Unwrap maps a 404 onto memstore.ErrNotFound so errors.Is works the same
// against the daemon as it does in-process. The MCP server runs over this
// client in the deployed configuration, and it routes a miss and a store
// failure to different channels (#165); without this the daemon collapses that
// distinction at the network boundary. A 409 is memstore.ErrConflict on the
// same reasoning: the request was refused for the caller to fix, not failed.
func (e *HTTPError) Unwrap() error {
	switch e.Code {
	case http.StatusNotFound:
		return memstore.ErrNotFound
	case http.StatusConflict:
		return memstore.ErrConflict
	}
	return nil
}

func isNotFound(err error) bool {
	if he, ok := err.(*HTTPError); ok {
		return he.Code == http.StatusNotFound
	}
	return false
}

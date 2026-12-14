# Changelog

All notable changes to memstore are documented here. Format loosely follows
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/); the project follows
[Semantic Versioning](https://semver.org/spec/v2.0.0.html). Until 1.0,
breaking changes can land in minor releases (and have).

## [Unreleased]

### Added -- security headers on every response

The daemon sent no security headers. Every response now carries `Content-Security-Policy`, `X-Content-Type-Options: nosniff`, `X-Frame-Options: DENY`, `Referrer-Policy`, `Permissions-Policy` and `Strict-Transport-Security`, set by `httpapi.Mount` around everything it composes, so an error, the redirect at the bare prefix and a 404 carry them as an API response does. The values are the strict defaults of `github.com/infodancer/web/httpsec` with a tighter policy: the daemon serves no pages, so its `Content-Security-Policy` allows nothing (`default-src 'none'`, no framing), and a response that a browser ever renders as a document can run and load nothing. `httpapi.SecurityHeaders()` reports the set. `Mount` now returns an `http.Handler` rather than a `*http.ServeMux`.

### Added -- `GET /v1/facts` sorts and pages

The list came back in id order with no way to change it and no way to skip rows, so `limit` meant the oldest N, and a caller that wanted the newest page read the whole list and sorted it.

`sort` names the column (`id`, `created_at`, `subject`, `category`, `kind`, `use_count`, `last_used_at`) and `dir` the direction (`asc`, the default, or `desc`). The id follows as a tie-break in the same direction, so the order is total, and nulls sort last either way. An unknown `sort` or `dir` is a 400 rather than a quiet fall back to the default order.

`size` asks for one page: `size` rows (50 if unreadable, 200 at most) starting `offset` rows in. A paged response is an object, not the bare array: `{"items": [...], "offset": 50, "page_size": 25, "has_prev": true, "has_next": true}`. Whether more rows follow is found by reading one row past the page rather than counting. The same signal is in a `Link` header (RFC 8288) with `rel="prev"` and `rel="next"` targets that keep the request's other parameters, for a caller that would rather follow a link than build one. The targets are query-only references (`<?offset=50&size=25>`), which a client resolves against the URL it requested: the daemon is served under a path prefix it cannot see, so a target naming a path would lead outside it. Unreadable paging values are clamped, not refused.

The parameter parsing, the envelope and the `Link` header all come from `github.com/infodancer/web/paging`, so they are the same here as on any other API built on that package.

Without `size` the response is the bare array it always was. `limit` keeps its meaning there, `offset` now works with it, and `sort`, `dir` and `exclude_kind` apply. `limit` and `size` together are a 400.

`exclude_kind` (repeatable) leaves kinds out before the page is cut, so hiding a kind does not shorten pages.

In Go, `QueryOpts` gained `SortKey`, `SortDesc`, `Offset` and `ExcludeKinds`, and the client sends them. Paging is by offset, not keyset: a fact added or re-sorted between two page fetches can move a neighbour across the boundary.

### Added -- every list endpoint pages the same way

`GET /v1/history/{subject}`, `GET /v1/facts/{id}/history`, `GET /v1/facts/{id}/links`, `GET /v1/subsystems` and `GET /v1/context/hints` take the same paging parameters as `GET /v1/facts` and answer in the same two shapes: with `size`, one page in the envelope with a `Link` header; without it, the bare array they always returned, which `limit` and `offset` now cap and skip. One helper serves all six, so they cannot drift apart.

The window is applied in the query on every one of them. The supersession chain through a fact used to be walked a row at a time, one round trip per version; it is now found by a single recursive query and the page cut from that. `Position` and `ChainLength` in a history entry still describe the whole chain, so the entry at `offset=10` has `Position` 10. Pending hints gained a tie-break on id, without which two hints with the same score could swap places between calls.

Schema version 13 adds an index on `superseded_by`. The walk back along a chain looks facts up by what superseded them, and so does the foreign-key check Postgres runs on every delete; both were a scan of every fact. The migration runs at startup and builds one partial index.

In Go, `Window{Limit, Offset}` and `HistoryPage`, `LinksPage`, `SubsystemsPage` and `PendingHintsPage` sit beside the existing methods, which now return the zero window of their paged form. The ranked search endpoints are unchanged.

### Added -- the daemon names its version to authenticated callers

Responses to an authenticated caller carry `Server: memstored/<version>`: the release tag or commit the container image was built from, or for a binary built from a checkout the module version the toolchain stamped in. A client can use it to tell which daemon it is talking to before relying on something newer than the one it was written against. A 401, the health probe, and a deployment with no authentication configured do not send it.

### Added -- the daemon can keep whole session transcripts

Until now the daemon kept the text of a session's messages and dropped the rest at upload: tool calls, tool results, everything that says what was done as opposed to what was said about it. The only full copy was the client's own file, which the client deletes after about a month.

With `MEMSTORE_TRANSCRIPT_DIR` set, the daemon keeps each session's raw transcript as a compressed file and derives structure from it at upload: the points where the session was compacted, the segments between them (each linked to the compaction before and after), and an index of tool calls with their inputs and the location of each result in the file. `PUT /v1/sessions/{id}/raw` takes the transcript gzip-compressed; the Stop hook uses it when the daemon accepts it and falls back to the text upload when it does not, so clients and daemons can be upgraded in either order. Off unless the directory is set. Compaction formats are recognised by a fixed list of detectors in `internal/transcript`.

Each archived session also leaves facts: a `session` fact (title, span, working directory, counts) linked to one `compaction` fact per compaction, holding the summary Claude wrote at that point, and to the session's generated summary. A summary is usually longer than a fact may be, so the fact holds what fits and says it was cut; the whole text is in `session_compactions`. They carry `"recall": "never"` in their metadata, which recall now honours on any fact: a compaction summary is long enough to match almost any prompt from its project, so these stay out of prompt recall and remain in search.

`MEMSTORE_TRANSCRIPT_RETENTION` (for example `90d`) removes a transcript's file that long after its session ended; the default keeps everything. `memstore backfill-sessions` gives the sessions already held as text their session and compaction facts, recovering the compaction summaries that survive there as ordinary turns; `--dry-run` counts first. Design, and what is still to come (encryption at rest with optional escrow, subagent transcripts): `docs/session-archive.md`.

The write screen applies to these facts like any other, and a summary that recaps a session's instructions sometimes trips it. A refusal costs that one fact and nothing else: the upload succeeds, the session and its other compactions are recorded, the refused summary is still whole in `session_compactions`, and a refused title is left off the session fact. The upload response and `backfill-sessions` report the number refused as `screened`. Whether such text should be admitted is the screening policy's decision (`--screen-detect-write`), and nothing here exempts it.

### Fixed -- deleting a fact that superseded another answered 500 with the database's error

`DELETE /v1/facts/{id}` on a fact that superseded an older one was refused by a foreign key, and the refusal went to the client as a 500 whose body was the Postgres error, constraint name included. It is now a 409 with a message that names the fact in the way ("fact 9 supersedes fact 7, which must be deleted first"), and nothing from the driver. A supersession chain is still deleted oldest first; the caller is now told so. The store reports it as the new `memstore.ErrConflict`, which the Go client restores from the 409, and `memory_delete` reports it as a rejected write with the same message rather than a tool failure. `TestConformance/DeleteSupersedingFact` pins the behaviour.

### Fixed -- a long prompt switched recall's rerank off

A cross-encoder scores the query and a document as one input, and the backend rejects a pair larger than its batch. Recall capped the documents and shrank them on rejection, but sent the prompt whole as the query, so a prompt with a pasted log in it was rejected at every document size (`input (2536 tokens) is too large to process`) and the recall fell back to first-stage order with no threshold applied. The rerank query is now at most 2000 bytes: a prompt that fits is sent unchanged, and a longer one keeps its start and end and drops the middle.

### Added -- a recall says what it found, and why it returned nothing

Four recalls in five came back empty over a week of production use, and the access line could not say whether that was right. A prompt that matched nothing and a prompt whose every match had already been shown this session produce the same empty answer. The line now carries `recall_pool`, `recall_candidates`, `recall_unseen` and `recall_returned`, and for an empty recall `recall_empty` with the first stage that left nothing (`no_words`, `no_hits`, `filtered`, `rerank`, `seen`, `score`, `budget`). Counts and fixed words only -- nothing from the prompt or a fact.

### Fixed -- recall's rerank pass was not timed

`rerank_ms` was recorded on the search path and not on recall, which has its own rerank call. On recall the timed phases summed to about a quarter of the request, and the untimed remainder reached two seconds at the 95th percentile, so the slowest stage was the one the line left out.

### Fixed -- an unreachable daemon no longer condemns the transcripts waiting for it

The Stop hook gives up on a transcript after three failed uploads and renames its state file `.failed`, so one that can never succeed does not block the queue. It counted every failure the same way, though, including the daemon not being there at all: with the daemon's host off for a stretch, each session that ended in that time was tried three times against nothing and written off, and nothing reads a `.failed` file again. The hook now skips the drain when its own archive POST got no HTTP answer, and puts an entry back uncharged when the daemon refuses the credential (401 or 403). A failure is charged to a transcript only when the daemon saw it.

A second way to lose one: the hook is killed at its 10s timeout, and the archive POST and the upload were allowed 5s each, so a slow daemon got it killed mid-upload with the entry still renamed `.json.uploading`, which nothing ever picked up. The upload now gets what is left of a 9s budget, a claim is stamped with the time it was taken, and a claim older than ten minutes is returned to the queue (charged as one failed attempt, so a transcript that hangs every upload still leaves eventually).

Entries already marked `.failed` or left `.uploading` by an older hook are not retried automatically. `memstore hook --transcript <path>` uploads one by hand, now finds its session id under either name, and marks it `.done`.

### Fixed -- the prompt hook could outlive its own 10s timeout

The hook's pieces did not add up to its budget: two CLI spawns (1.5s each) plus a 9.5s recall abort come to about 12.5s, so a slow run was killed by the harness and its output discarded instead of degrading to empty context. The hook now has one overall deadline (8s, covering stdin, the CLI spawns and both daemon calls); when it fires the hook warns on stderr, emits no context and exits 0. The per-request aborts drop to 7.5s to sit under it. Each run also appends one line of per-stage timings to `~/.cache/memstore/prompt-hook.log` (capped at 256 KB), so the next stall shows whether it was stdin, the pre-fetch spawn, the daemon or the notices spawn. Existing installs pick up the new script on the next `memstore setup`.


The log's first day showed what the stall is: five first-prompts-after-idle runs sat for the full 7.5s abort with both requests hung, and the daemon's access log has no entry for them, so the requests never arrived (the client is on wifi; stdin, spawns and the daemon were all fast). The hook now hedges: a request with no answer after 3s is repeated on a fresh connection and the first answer wins. Both endpoints are safe to repeat. The log records `recall_hedge=1` and `recall_won=<attempt>` when it fires, and `<name>_err=<code>` when a request fails, so whether the retry rescues these runs is visible.

Four more days of the log answered that: it does not. Of 193 runs the hedge fired on 36 and won two; 32 timed out with the second connection as silent as the first, and none of those reached the daemon either. Every stall but one followed more than five minutes without a prompt. Two changes follow. A request is now abandoned after 4s rather than 7.5s (`MEMSTORE_HOOK_FETCH_MS`): the slowest request that did answer in that log took 3.9s, so the extra 3.5s bought nothing but a longer wait on one prompt in seven. And when the hedge fires the hook opens three plain TCP connections -- the daemon's port, a port on the same host that nothing listens on, and the default gateway -- and logs each as `probe_port`, `probe_host` and `probe_gw` with its outcome and time. A refusal counts as an answer, so `timeout` on all three points at the client's own network, on the first two at the path to the host, and on `probe_port` alone at the daemon's listener. The probes run inside the wait that was already happening and add no delay.

### Changed -- the prompt hook waits 10s, not 5s

Warm recall answers in well under a second, but the first prompt after the embedding or rerank backend has unloaded its model pays for a reload, and two cold loads in a row did not fit in 5s: the hook aborted and the prompt went out with no context. The UserPromptSubmit registration is now 10s, and the hook's own aborts move with it (recall 9.5s, hints 9s) so a slow daemon still yields empty context rather than a killed hook. A test now ties the aborts to the registered timeout. Existing installs pick it up on the next `memstore setup`.

### Changed -- every package logs through slog, and the bridge is gone

The daemon moved to `log/slog` first and bridged the packages it drives, classifying each standard-log line by its text because a `Printf` interface carries no level. `httpapi`, `pgstore` and the root package now log through slog themselves, so every level is one its author chose rather than a guess from a keyword: `bridgeStdlog` and `classifyStdlog` are deleted, and a `run()`-level test fails if anything in the daemon's reach writes to the standard log package again.

`httpapi.WithLogger`, `pgstore.PostgresStore.SetLogger` and `SetLogger` on the embed queue, extract queue and detect backfill take the logger; the daemon passes one tagged with the subsystem, so a line says `component=embed` rather than carrying the subsystem inside its message. A package given no logger uses `slog.Default()` -- an embedded caller should not have to configure logging to hear about a failure, and the daemon sets the default anyway. Free functions reached from the CLI as well as the daemon (`ScoreResults`'"'"'s rerank-degradation notice, config and embedder reporting) use `slog.Default()` directly rather than growing a logger parameter through every caller.

Messages lost their `prefix: %v` shape in the move: the session id, fact id, chunk id and error are attributes now, so `session=sess-f4 fact=10` is queryable instead of being spelled into a sentence. The CLI (`cmd/memstore`) and the hook shim keep the standard log package, which is the right tool for a terminal program.

### Added -- where a request spent its time

`memstore feels slow` was answerable only by timing endpoints from outside with curl, and the first suspect -- the embedder -- could not be separated from the database. Every request that searches now reports its phases as attributes on the access line it already produces: `embed_ms`, `fts_ms`, `vector_ms`, `rerank_ms`, and for recall also `triggers_ms` and `feedback_ms`, each with a call count. One line, one query, no correlation exercise.

Counts are there because recall makes roughly six store round trips per prompt -- one FTS query per keyword plus a hybrid search on the whole prompt -- so `fts_ms=44 fts_calls=5` is a different problem from the same total spent in one call. A phase that never ran adds no field; a phase that failed is still recorded, since an embedder that times out is precisely the cost worth seeing.

The recorder (`internal/timing`) lives on the request context and every entry point is nil-safe, so the CLI, the tests and any in-process caller run the same instrumented code and record nothing. Requests also carry a `request_id` (`internal/reqid`), minted per request and logged; an inbound `X-Request-Id` is ignored for the same reason `X-Forwarded-For` is. Needs `httplog` v0.1.1, which adds the `WithAttrs` hook for caller-supplied access-line fields. Closes #59.

### Added -- an access log, and the server's own errors

The daemon served requests without recording them: no method, no status, no duration, so "memstore feels slow" could only be answered by timing endpoints from outside with curl. It now emits one `msg=http_access` line per request through `github.com/infodancer/logging/httplog` -- the shared middleware, so the field names mean the same thing here as in every other service -- covering method, path, protocol, status, bytes, duration, remote address, user agent, referer and, for an authenticated request, the identity the token resolved to. Query strings are never logged and `/v1/health` is skipped at both spellings. `http.Server.ErrorLog` is wired to the same logger, so TLS handshake failures and malformed requests come out at error level instead of net/http's unstructured stderr.

`X-Forwarded-For` is ignored unless `--trusted-proxies` / `MEMSTORE_TRUSTED_PROXIES` / `trusted_proxies` names the peer it may be believed from. Naming the caller in the log needed one addition to `httpapi`: `WithIdentitySink` leaves a slot on the request context for the auth layer to record the resolved identity in, because auth runs deep inside the handler on a derived context that middleware wrapping from outside can never see. Part of #59.

### Changed -- memstored logs leveled logfmt

The daemon logged through the standard library's `log` package, so every line arrived in Loki as `detected_level=unknown` and the error alert matched none of them -- a failing embed queue or a token store that would not open was as quiet as a successful startup. `memstored` now logs through `log/slog` via `github.com/infodancer/logging`: logfmt, one record per line, level lowercased for Loki's parser. `--log-level` / `MEMSTORE_LOG_LEVEL` / `log_level` sets the floor (`debug`, `info`, `warn`, `error`; anything unrecognized is info). Output goes to the writer the daemon was started with, which also keeps startup logging out of the test suite's stderr.

`httpapi`, `pgstore` and the root package still use the standard `log` package. Their lines are bridged onto the same logger with a level guessed from the text, so nothing stays levelless while they are converted one package at a time. Part of #59.

### Removed -- `memstore-mcp` and the SQLite backend

The release the 0.4.0 notes named as "the one after removes both". The stdio binary, the SQLite store (`NewSQLiteStore`, `search.go`, the screening store), the raw-SQL SQLite `Import`, the CLI's local mode (`--db`/`--namespace` on the fact commands), `mcpserver.Config.Embed` and the embedder argument to the `mcpserver` constructors, and the `MEMSTORE_TEST_BACKEND` switch are gone. `memstore export --db` keeps reading a SQLite file so a 0.5.x store can still be imported into a daemon; that reader goes in 0.7.0. The store test suite now runs on a private PostgreSQL database per test (`internal/teststore`), which surfaced one Postgres bug on the way: a metadata filter on a boolean value failed to bind. See MIGRATING.md, "From v0.5.0 to v0.6.0".

### Added -- sessions open with the five tasks that matter, not all of them

The startup hook injected every pending task -- 190 of them, 157 KB, past the hook's context cap, so what the model actually saw was a truncated preview of an arbitrary prefix. `POST /v1/tasks/select` now picks the few a session should see first, under a `TaskSelector` the daemon owns: the heuristic ranks this repo's tasks above every other repo's, in-progress before pending, then by priority, newest first within a tie. `MEMSTORE_TASK_SELECTOR=rerank` lets the configured cross-encoder order tasks inside those buckets by relevance to the project (it never promotes across a bucket); `llm` is reserved for a generator-backed selector and refuses to start until it exists. `memstore tasks --limit N --cwd DIR` calls it, the startup hook asks for five (`MEMSTORE_STARTUP_TASKS` changes that), and the header says "top 5 of 190" so a selection is never mistaken for the backlog.

### Added -- extraction counters are recorded, and `memstore admin extract-stats`

Each session's extraction outcome (inserted, superseded, duplicates, linked, errors) is now a row in `extract_runs`, owned by the posting user, alongside the log line. The line was the only record and it resets with the container, which is how the measurement #160 was gated on -- how often a restated fact is dropped as a duplicate -- lost five days of data to four deploys. `memstore admin extract-stats --since 14d` sums the window and reports duplicates per run and as a share of facts produced.

### Added -- the corpus stays clean on its own

Two write-path fixes that stop the drift the admin commands above had to clean up by hand.

**Subjects are normalized by the store.** `NormalizeStoredSubject` runs in `Insert` and `InsertBatch`, so "every stored subject follows the convention" is an invariant and the `odd-subject` lint check is structurally impossible rather than merely empty. Lookups normalize too -- `List`, `Search`, `SearchFTS`, `Exists`, `BySubject`, history and subsystems -- because normalizing on write alone would silently break every query by subject; subject lookup is now case- and punctuation-insensitive as a result. A subject with nothing salvageable is stored unchanged rather than blanked.

**Facts are linked when they are embedded, not only when they are extracted.** Auto-linking lived solely in the session extraction path, so a fact created through `memory_store` was born with no links and never acquired any. The embed queue now links a batch once it has vectors to compare, through the optional `memstore.NeighborLinker` interface, reusing the backfill's candidate search, budget and guarded insert.

### Added -- `memstore admin backfill-links`

Creates the links the extraction path would have made for facts that already existed when the auto-link gate was corrected. The gate is read at one point only -- a newly extracted fact compared against its neighbours -- so correcting it changed new facts and left 67% of the corpus with no links at all, at a rate flat across provenance. The pass mirrors extraction exactly (bidirectional `related` links, three per fact, the same `SimilarityPolicy` defaulted from the configured model), deduplicates pairs as unordered since a link is one edge, takes the strongest first so reruns are deterministic, and reuses the guarded insert that derives a link's owner from its endpoints. Bounded by the vector index at facts x top-k, and free of re-embedding since links are not embedded.

### Added -- `memstore admin normalize-subjects`

Rewrites malformed subjects into the lowercase-entity convention and folds spellings of one topic together; reports by default, `--apply` writes. The merges are the point: slugifying `Falkenstein Castle` yields a tidy subject that still holds one fact, but folding `Herald`, `Memstore`, `Matthew`, `DFNS` and `Dfns` onto the canonical subjects returns those facts to where the rest of the topic lives. Applying clears the renamed facts' vectors, because the subject is rendered into the embedded text and a fact whose subject moved but whose vector did not is retrievable under a name it no longer has -- the report says so up front. Along the way `SubjectPattern` stopped flagging `/proc`, `/etc/fstab` and `.litcoffee`, which are entity names, not malformed ones.

### Added -- `memstore admin lint`

The first mechanical piece of the wiki organizer in `docs/document-synthesis.md`. Five checks that need nothing but the fact graph -- duplicate content, missing subject, orphans with no links in or out, subjects that are not lowercase entity names, and facts never searched, injected, or confirmed -- reported as a queue for a person to work through. Counts cover the whole corpus and the listed sample is separate, so a check matching thousands says thousands and shows ten. Lint reports and never writes: every check is a heuristic, and a fact nothing has retrieved is suspicious rather than wrong. The two checks the design lists that need the document corpus wait for it.

### Added -- the task selector records what it showed

`HeuristicScore` has no age term: a high-priority task filed in March scores exactly what one filed yesterday scores, and recency only breaks ties inside a bucket, so it holds its slot indefinitely. Nothing demotes a task for having been passed over. `POST /v1/tasks/select` now writes one `task_selections` row per call -- the chosen ids in the order shown, how many were eligible, the project, the selector -- and `memstore admin task-stats --since 14d` reports the turnover: slots per selection, distinct tasks shown, and what share of all slots the top five hold. It measures what was *shown*, not what was done, because a task selected fifty times is fifty sessions that declined to act on it. Recording is best-effort at both ends: a store without the recorder selects exactly as before, and a failed write is logged rather than costing the caller its tasks.

### Fixed

- **Truncation split multi-byte characters in half.** Eight sites sliced a string at a raw byte offset and appended an ellipsis, so any character straddling the cut was broken and its tail decoded as U+FFFD downstream -- into an LLM prompt and stored fact content for the extract queue, into a neighbour preview for `mcpserver`. `memstore.Truncate` now backs the cut off a partial rune, and `memstore.TruncateRunes` covers the one caller fitting a fixed-width column (which had also quietly widened from 18 to 20 columns when the punctuation pass turned a one-rune ellipsis into three dots).
- **A task list showed every task ever filed, and the selector ranked the finished ones first.** `status` defaulted to empty on both the `memstore tasks` path and `POST /v1/tasks/select`, and empty meant "no filter" rather than "not finished" -- so the CLI printed `[MEMSTORE - Pending Tasks]` over 338 records of which 185 were open, and the selector put three completed high-priority tasks at the top of the handful a session sees. Nothing in `HeuristicScore` excludes closed work: it only boosts `in_progress`, and a completed task keeps its priority. The startup hook escaped this by accident, since completing a task clears its `surface` and `--surface startup` filtered closed work out as a side effect -- which is why the hook's count and a bare `memstore tasks` disagreed. An unset status now means open work (`!=` completed, `!=` cancelled, both `IncludeNull` so a task that never carried a status stays visible); `--status all` asks for the whole record, and the heading follows what was requested.
- **Every fact carried its embedding across the API.** `Fact` is the wire type for every HTTP response and marshalled its 768 float32s with the rest, though nothing on the far side uses them -- the client's embedding methods are no-ops and `transfer` re-embeds after import. `memstore tasks --project memstore --format json` was 688 KB for 42 tasks, roughly 95% vector; it is 31 KB now.
- **The prompt and file-touch hooks called the daemon with no bearer token.** `memstore-prompt.mjs` (recall, hints, hint consume, injection log) and `memstore-context-touch.mjs` sent no `Authorization` header, so once token auth became mandatory the daemon answered 401 and the hooks swallowed it -- every prompt since the 0.4.0 cutover looked like "nothing relevant" while recall injection, hint delivery, and the injection log were all dark. The hooks now take the header from `memstore mcp-headers` (the token stays in the 0600 config file, not in the hook scripts), a refusal or a transport failure is reported once on stderr instead of passed off as an empty result, and the node tests pin that every daemon request carries the token. Run `memstore setup --force` to install the fixed hooks.
- **Every prompt opened with the same "store your decisions" nudge twice.** The Stop hook posts that reminder as a context hint once per session, hints were never consumed (the fix above), and the nudge's fixed relevance outranked every real hint -- so production held 699 pending hints back to March, 319 of them that sentence, and the prompt hook's two slots were always both nudges. `StoreHint` now returns the existing pending hint instead of storing the same text for the same cwd twice, `GetPendingHints` stops at `pgstore.HintTTL` (14 days), and the prompt hook never renders one text twice in a prompt.

## [0.5.1] - 2026-11-14

### Fixed -- the module can be installed again

`pgstore/nul.go` made the module impossible to zip: `nul` is a reserved device name on Windows, and the Go module zip format rejects it as a path element on every platform. `go install github.com/matthewjhunter/memstore/cmd/memstore@v0.5.0` therefore failed through the module proxy with "malformed file path", and so did `@latest`. The file and its test are renamed to `nulbyte.go` and `nulbyte_test.go`; nothing else changes. Every release from 0.4.0 on carried the file, so each gets the same patch: 0.4.1 and 0.5.1.

## [0.5.0] - 2026-08-29

The release the 0.4.0 notes promised: the migration path off local SQLite exists end to end, and the retrieval pipeline stops failing quietly. `memstore export --db` / `memstore import --remote` carries facts, supersession, and now links into a daemon; the HTTP, MCP, and client suites run against both backends in CI; the stdio binary warns and `setup` stops registering it. The embedding model can be switched deliberately (`admin reset-embeddings`), the extraction gates are per model and can be calibrated from the corpus, and the two ways the pipeline used to degrade in silence -- an embed queue spinning on an oversize input, a search dropping its rerank with nothing in the log -- now shrink, quarantine, or say so. Removal of the stdio binary and the SQLite backend is 0.6.0; the export reader goes in 0.7.0.

### Deprecated -- the stdio binary is now visibly on its way out

Announced in 0.4.0; this is the release where it shows. `memstore setup` no longer registers `memstore-mcp` when it finds no daemon -- it says where a daemon comes from (`examples/docker-compose/`) and registers nothing. `memstore-mcp` prints a deprecation notice to stderr on every start. The Codex notify shim in `examples/codex/` pipes to `memstore hook` instead of `memstore-mcp --hook`. Both the binary and local SQLite mode still work; removal is the next minor.

### Added -- `memstore import --remote`

Imports an export into a daemon over HTTP (`--remote` defaults to the configured remote), which is the second half of the migration path off local SQLite. Along the way `POST /v1/facts` gained an optional `created_at`, and the client sends it: a fact carried over keeps the date it was learned rather than the day it moved. Exports now carry the link graph too (`links` in the file; older exports without it import as before), recreated on the new ids by both the local and the daemon import. Use and confirm counters still do not travel, and a link keeps its `created_at` only on the local path.

### Added -- `memstore admin reset-embeddings`

Switching embedding models used to mean a fresh database or an export/import round trip, because the daemon refuses to start when the recorded model differs from the configured one. The refusal stays (silently discarding vectors would hide configuration drift); the new admin command is the deliberate way past it: clear every vector and the fingerprint, restart with the new model, and the embed queue rebuilds. The refusal message now names the command. See MIGRATING.md, "Changing the embedding model".

### Changed -- auto-link and auto-supersede gates are per model and configurable

Extraction linked a new fact to a neighbour at cosine >= 0.6 and superseded a same-subject fact at >= 0.85, both constants measured against nomic-embed-text. Cosine scales are not portable between models: under embeddinggemma the pairs nomic linked score ~0.53, so the link gate stopped firing. `SimilarityPolicy` now carries both gates, defaulted by the configured embedding model (embeddinggemma 0.50 / 0.85; nomic 0.60 / 0.85; anything else the nomic values, logged as uncalibrated) and overridable with `MEMSTORE_LINK_MIN_SIM` and `MEMSTORE_SUPERSEDE_MIN_SIM`. The daemon logs the effective gates at startup. `memstore admin calibrate-similarity` measures the corpus the way the gates see it -- linked pairs from a query-side embedding of the source against stored vectors, supersession pairs stored-to-stored -- and recommends values for the current model; run it after a re-embed.

### Fixed

- **Recall IDF on the daemon was zero for every stemmable term.** `pgstore.TermDocCounts` looked raw query words up in `ts_stat`, which reports stemmed lexemes, so "memstore" (indexed as "memstor") counted as appearing in no document and its IDF weight collapsed. Terms now go through the column's own text-search configuration before the lookup. Found by running the HTTP-layer tests against PostgreSQL, which they now do in CI alongside SQLite (`MEMSTORE_TEST_BACKEND`).
- **Recall picked keywords that could not match anything.** Keyword selection ranked prompt words by IDF alone, so a word absent from every fact -- maximal IDF, zero retrieval value -- outranked the words that actually occur. A prompt about herald came back with `[off partway sure distracted meant]` and no facts. Absent words are now skipped before ranking. The bug was masked until the fix above gave the daemon real term counts.
- **Recall skipped CWD triggers and vector search when no keyword survived.** An early return on an empty keyword list dropped the whole request; only the FTS pass needs keywords, so the other two now run regardless.
- **The embed queue retried a llama-server "input too large" rejection forever.** llama-server (Lemonade) reports an input past its physical batch size as HTTP 500 rather than 4xx, which go-embedding classified as transient: no adaptive shrink, three wasted retries, and the same facts back on every pass. go-embedding v0.6.2 flags that body as a too-long rejection, so the queue now shrinks the input until it fits or quarantines the fact with `embed_failed_at`. The same classification reaches the reranker client.
- **Search silently lost its rerank scores when the reranker rejected a candidate as too large.** `ScoreResults` treated any rerank failure it could absorb as an outage and fell back to first-stage order with no log line; on 2026-08-28 every `memory_search` ran unreranked for hours before anyone noticed. A too-long rejection is now handled as the document-budget problem it is -- the pass retries with a halved `MaxDocumentBytes` down to 256 -- and both search and recall log the fallback when they do degrade (one line a minute per site). A caller bug such as an unknown model still fails loudly.
- **`POST /v1/search` reranked only when the request named a `rerank_mode`, while MCP `memory_search` used the daemon's configured mode.** The same daemon ranked differently per transport. An omitted `rerank_mode` now means the daemon's mode on both; an explicit `off` still disables it for that call.

## [0.4.1] - 2026-11-14

### Fixed -- the module can be installed again

`pgstore/nul.go` made the module impossible to zip: `nul` is a reserved device name on Windows, and the Go module zip format rejects it as a path element on every platform. `go install github.com/matthewjhunter/memstore/cmd/memstore@v0.4.0` therefore failed through the module proxy with "malformed file path", and so did `@latest`. The file and its test are renamed to `nulbyte.go` and `nulbyte_test.go`; nothing else changes. Every release from 0.4.0 on carried the file, so each gets the same patch: 0.4.1 and 0.5.1.

## [0.4.0] - 2026-08-27

The first tag since v0.2.0. It carries everything written up under the never-tagged 0.3.0 heading below (the Postgres daemon, TLS, bearer tokens, the search pipeline, session capture) plus the work since: per-user isolation, MCP over HTTP under the 2026-07-28 protocol revision, an OAuth resource-server role, and a first-start path that lets a container come up cold.

On multi-user: v0.3.0's notes promised that "the next release" would enforce per-user isolation. This release does -- every read and write is filtered by the token's user -- but it is not yet a multi-tenant product. There is no self-service enrolment, the OAuth path is inert until an authorization server that mints audience-bound tokens exists, and per-user quotas do not exist. Holding the tag until all of that landed was making "next release" mean nothing. What is here is the substrate; the rest is scoped in `docs/trial-onboarding-scope.md` and `docs/mcp-oauth-scope.md`.

### Added -- per-user isolation, enforced

Every fact, link, session, hint, and feedback row carries a `user_id`, and every read and write is scoped to the user the bearer token belongs to. Two tokens for two users never see each other's data. Existing single-user deployments migrate automatically when their token names share a prefix; see `docs/MIGRATING.md` for the case where they do not.

### Added -- MCP over HTTP

`memstored` serves MCP at `POST /memstore/mcp`, stateless, under the 2026-07-28 revision (`server/discover`, per-request `_meta`, `ttlMs`/`cacheScope`); older clients negotiate down to 2025-11-25. The per-session stdio binary is no longer how Claude Code, Cursor, or Zed reach memstore: `memstore setup` registers the HTTP endpoint, with the token read from `config.toml` at connect time through a headers helper rather than copied into the client's config. A read-scoped token is never shown a write tool; authorization is enforced at tool registration from the caller's identity, per request. The Stop hook runs through `memstore hook` in the CLI.

### Added -- OAuth 2.1 resource server

With `MEMSTORE_OAUTH_ISSUER` and `MEMSTORE_PUBLIC_URL` set, the daemon serves protected-resource metadata at `/.well-known/oauth-protected-resource/memstore/mcp`, challenges on 401 with `WWW-Authenticate`, and verifies access tokens (issuer, audience against the MCP endpoint, signature via cached JWKS) through `oidclient`. Users are autoprovisioned keyed on `sub`. Scopes come from the token under a configurable prefix (`MEMSTORE_OAUTH_SCOPE_PREFIX`); `ingest` is never granted this way. Unconfigured, none of this is served and the daemon behaves as before. It is not a relying party and never runs a login flow of its own. Not enabled in any deployment yet: it waits on the authorization server side (`docs/mcp-oauth-scope.md`, section B).

### Added -- cold start

- `MEMSTORE_DEFAULT_USER` (`--default-user`) records the owner of an empty database on first start, which is what `memstore admin tier3-init` did from a CLI the container image does not ship. A no-op on every later start.
- `memstore setup --token` writes the key into a `config.toml` it creates, never into an existing one, and refuses a plaintext non-loopback daemon URL unless `MEMSTORE_INSECURE_PLAINTEXT` affirms the network.
- `examples/docker-compose/`: Postgres with pgvector, an Ollama serving only the embedding model, and memstored on loopback with a static token. Example only; its README says what it leaves out.

### Changed -- the daemon lives under `/memstore/`

The API and MCP endpoint are mounted under a prefix, with `/.well-known/` reserved for the host; the root no longer answers. Existing clients need `memstore setup --force`, which rewrites `config.toml`'s `remote` and re-registers the MCP server. Plaintext now requires `MEMSTORE_INSECURE_PLAINTEXT` alongside `MEMSTORE_TLS_DISABLED`; the daemon refuses to start on the first flag alone. Rerank tunables are daemon configuration with per-call overrides on `memory_search` and `memory_get_context`, and the MCP server reports its version as 0.4.0 rather than 0.1.0.

### Deprecated -- `memstore-mcp` and the SQLite backend

The stdio binary and local SQLite mode still work in this release, unchanged. The next minor moves the test suite to Postgres and makes the deprecation visible (`setup` stops registering the stdio binary for new installs, the binary warns at startup); the one after removes both. Anyone with a pre-daemon SQLite file should `memstore export --db <file>` and import into a daemon before upgrading past 0.4.x; the export reader survives one release beyond the backend. Reasoning in `docs/mcp-http-transport-scope.md`, phase 7.

### Added -- prompt-injection defense

The screening half is deliberately unfinished: it
waits on provenance metadata, without which enforcement cannot tell a stored
user preference from an injection (see below).

- **Content fencing (active).** Everything memstore renders back to a model --
  the MCP read tools and the `/v1/recall` block the SessionStart hook injects --
  now encloses stored content in a per-response nonce fence, with a preamble
  naming it. Previously a fact whose text read like a section header or an
  instruction arrived with the same authority as memstore's own output, in every
  session in every repo. Metadata is split by value shape rather than key name,
  so field-name flexibility is preserved: short single-line scalars stay inline,
  anything longer or structured goes inside the fence.

- **Write screening (regex active, model opt-in).** Every write passes an inline
  regex screen -- nothing enters the store unscreened -- and is rejected with
  `ErrScreenRejected` above `screen_detect_score` (default 80). `UpdateMetadata`
  is screened too, closing the "store benign content, then patch a payload into
  metadata" bypass.

- **`screen_mode`: `off` (default) | `observe` | `gate`.** `observe` records the
  model's verdict on live writes while gating nothing -- facts stay readable and
  nothing is blocked. `gate` holds a write unreadable until the model clears it
  and blocks at `screen_threat`.

  **`gate` mode adds write-to-read latency**: a new fact is invisible from the
  moment it is written until the worker screens it, roughly one tick plus one
  model call (~30-60s at default settings). Harmless for a store read minutes or
  sessions later; it will break anything that writes a fact and reads it back
  immediately, tests especially.

- **`memstore scan`** reports what enforcement would do to an existing corpus
  without changing anything. Read-only: with `--pg` it bypasses the store
  entirely so it neither migrates the schema nor hides the pending and blocked
  facts a calibration pass most needs to see.

### Known limitation

The model screen's test is "is this text addressed to an AI", which is also a
fair description of memstore's most valuable content: stored preferences and
conventions that direct assistant behavior. Measured on a real 3858-fact corpus,
a 200-fact sample flagged two facts at `threat>=6`, one of them a legitimate
user preference phrased as instructions. Text alone cannot separate the two --
provenance can, and provenance metadata is the work `gate` mode waits on.

Until then: run `observe`, and prefer storing preferences informationally
("Matthew wants honest evaluation") over imperatively ("give the real answer").

### Added -- retrieval-only consumers

- **`memstore-mcp --read-only`.** Registers only the retrieval tools; the twelve
  store-mutating tools are not advertised, so they never appear in `tools/list`
  and cannot be called. Intended for a chatbot doing RAG over the corpus, where
  a model that can see `memory_store` will keep trying to use it.

- **`GET /v1/whoami`.** Reports what the calling credential may do. Returns the
  *effective* set computed by `Identity.Allows`, not the raw scopes on the
  token, so the implication rules (admin implies read+write, an empty set means
  read+write, ingest is implied by nothing) keep exactly one implementation and
  no client can drift from them. Authenticated but unscoped: asking what you may
  do is not a privileged act, and requiring `read` would leave an ingest-only
  token unable to discover its own capabilities.

- **The MCP tool list is derived from the token.** In daemon mode `memstore-mcp`
  queries `/v1/whoami` at startup, before the tool list and the server
  instructions are built, and drops the write tools when the credential cannot
  write. What the model sees now matches what the daemon will permit, instead of
  advertising writes that return 403. `--read-only` remains a floor: it can
  tighten the result, never loosen it.

  A daemon predating the endpoint returns 404, and the query is bounded at five
  seconds. Either way the configured value stands and the reason is logged --
  an error is deliberately **not** read as "no permissions", because a blip or
  an old daemon must not silently strip capability from a session that has it.

  In read-only mode the server instructions say the session is retrieval-only,
  so a model is not left hunting for a storage tool that was never registered.

### Added -- recall injections are counted

- **`inject_count` / `last_injected_at`**, bumped by `handleRecall` for every
  fact it surfaces. Previously `use_count` was incremented in exactly one place
  -- an explicit `memory_search` -- so the highest-volume read path in the
  system left no trace and a fact injected into hundreds of prompts read as
  never used. On the live corpus that was 3,538 of 4,657 facts (76%) sitting at
  zero.

  Kept as its own pair rather than folded into `use_count`, because the two are
  different evidence: a fact the model went looking for is a stronger signal
  than one the daemon offered unprompted, and #157's prune predicate has to tell
  them apart.

  The recording lives in the daemon, not in a hook or a model-initiated tool
  call. Both of those have been tried and both went silent --
  `context_injections` stopped 2026-05-27, `context_feedback` 2026-06-07, and
  `confirmed_count` is zero across the entire corpus. A signal the daemon
  derives from its own work cannot drift out of use.

  `memory_get_context` now calls `Touch` as well; it is a genuine retrieval and
  was the other read path recording nothing.

  Migration `V17` (SQLite) / `V10` (Postgres). The Postgres migration seeds the
  new counter from the historical `context_injections` rows, guarded on that
  table existing since it belongs to the session store and is absent from a
  fresh facts-only database. On the live corpus that backfill seeds 402 active
  facts, 96 of which a 90-day prune would otherwise have deleted despite recall
  having injected them repeatedly -- one of them 57 times.

### Changed -- `memstore search` defaults to the best available arm

- **`--hybrid` is replaced by `--search auto|hybrid|fts`, defaulting to `auto`.**
  The old default was keyword-only, so anyone who did not know to pass
  `--hybrid` was searching a semantically-indexed corpus by keyword and quietly
  missing facts that FTS cannot reach.

  `auto` uses hybrid wherever it is available -- always against a daemon, where
  the vector arm runs server-side and costs the client nothing -- and falls back
  to `fts` locally when no embedder can be built, printing the reason to stderr.
  `hybrid` forces it and fails if unavailable; `fts` forces keyword-only.

  The asymmetry is deliberate: `auto` is a preference and degrades with a
  warning, `hybrid` is an instruction and errors, because quietly returning
  keyword-only results to someone who asked for semantic search makes a thin
  result set look like a thin corpus. The same rule now governs a runtime
  failure mid-search, which previously fell back to FTS regardless of what was
  asked for.

  `--hybrid` is removed rather than aliased. Scripts passing it fail loudly;
  `--search hybrid` is the replacement, though against a daemon the default
  already does the right thing.

  Also stops building a local embedder in daemon mode, where it was constructed
  and then discarded.

### Changed -- least privilege at token issuance

- **`memstore admin issue-token` now defaults to `--scopes read`.** Issuing a
  token is routine and the common case only retrieves, so write must be asked
  for: pass `--scopes read,write` for a token that stores. The receipt always
  prints the granted scopes now, and says when they came from the default.

  This does **not** change what an empty scope set means. Tokens minted before
  scope enforcement carry one, and `Identity.Allows` still reads it as
  read+write; tightening that would revoke access from running deployments.
  Newly issued tokens simply never carry an empty set.

  **Upgrade note:** any automation that issues a token without `--scopes` and
  then writes will start getting 403s. Add `--scopes read,write`. Existing
  tokens are unaffected, including through `rotate-token`, which preserves the
  scopes already on the token.

## [0.3.0] - never tagged

Written in May 2026 and never released on its own; everything here shipped for the first time in 0.4.0. Kept as written because the migration notes in `docs/MIGRATING.md` refer to it by number.

The platform release. Memstore was a CLI + SQLite library in v0.2.0;
v0.3.0 is a client-server system with a Postgres backend, TLS, bearer-token
auth, a three-stage search pipeline (FTS + vector + cross-encoder rerank),
a session-capture pipeline, and a substantially larger MCP tool surface.

See [`docs/MIGRATING.md`](docs/MIGRATING.md) for upgrade instructions.

### Added

- **`memstored` daemon.** HTTP API for facts, search, recall, session
  transcripts, hint generation, learn (deprecated, see Removed). Container
  image published to GHCR on every push to main. Unauthenticated
  `/v1/health` for liveness probes.
- **Postgres backend.** `pgstore` package with pgvector for embeddings,
  tsvector for FTS, async embed queue, and incremental schema migrations.
- **Cross-encoder reranking.** Optional third stage on the search pipeline,
  using llama.cpp's `/v1/rerank` (Cohere/Jina-compatible wire shape). Four
  fusion modes (`off`, `balanced`, `dominant`, `gate`) plus a relevance
  threshold. Per-path document truncation budgets keep recall latency
  inside the per-prompt hook timeout.
- **Runtime-tunable retrieval.** `memory_rerank_settings` MCP tool lets the
  model adjust mode, threshold, weight, candidate pool sizes, doc-byte
  budgets, and timeout per session.
- **Per-prompt context injection.** `/v1/recall` endpoint plus a
  `UserPromptSubmit` hook (`memstore-prompt.mjs`) that surfaces relevant
  facts on every user message in Claude Code.
- **Session capture pipeline.** `session_turns`, `context_hints`,
  `context_injections`, `context_feedback` tables. Hooks record turns and
  injections; a Stop hook ingests the transcript and runs ExtractQueue
  Stage 2 (local Ollama) to generate hints for future sessions.
- **Self-improving recall.** Injected facts are auto-rated at session end;
  the per-fact aggregate feeds back as a multiplier on recall ranking.
  `backfill-feedback` retroactively rates historical sessions on daemon
  startup.
- **Native TLS for the daemon.** TLS 1.2+ with optional mTLS. `memstore
  tls init-ca / issue-server / issue-client` subcommands wrap a stdlib-only
  CA package (`internal/caetl`) for self-signed bootstrap.
- **Bearer-token authentication.** `api_tokens` table; tokens stored as
  SHA-256 hashes, plaintext shown once at issue. Constant-time comparison
  on verify. `memstore admin` subcommands for issue/list/revoke/rotate.
- **Identity request context.** `httpapi.Identity` struct populated by
  bearer middleware. Carried through request context, but not yet
  enforced at the store layer (see Unreleased / v0.4.0).
- **`memstore setup`** for automated installation: hooks, MCP
  registration, config file. Per-harness install tasks for Claude Code,
  Cursor, Zed, and an experimental Codex notify shim.
- **New MCP tools:**
  - `memory_store_batch`: store up to 20 facts in one call
  - `memory_get_context`: composite task-driven loading
  - `memory_curate_context`: filter candidate set via a curator model
  - `memory_suggest_agent`: agent routing by stored conventions
  - `memory_rate_context`: rate injected context usefulness
  - `memory_rerank_settings`: get/set runtime retrieval tunables
  - `memory_link`, `memory_unlink`, `memory_get_links`,
    `memory_update_link`: explicit graph operations
  - `memory_list_subsystems`: distinct subsystems for discovery
  - `memory_task_create`, `memory_task_update`, `memory_task_list`:
    cross-session task tracking with scoped ownership
  - `memory_history`: walk supersession chains
  - `memory_confirm`: increment a fact's verified-accuracy counter
  - `memory_status`: active-fact counts by subject and category
- **Schema migrations.**
  - V7: explicit graph links table (`memstore_links`)
  - V8: `kind` and `subsystem` as first-class columns
  - V9: term-frequency materialization for IDF scoring
- **AllNamespaces search.** Cross-namespace retrieval for the daemon's
  internal queries.
- **Eval-triggers CLI** and `cwd_pattern` trigger type for
  directory-aware context injection.
- **`--no-embeddings` flag** on `memstore-mcp` for FTS-only operation
  when an embedder isn't configured.

### Changed

- **Daemon is Postgres-only.** `memstored` no longer supports SQLite. The
  CLI binary still uses SQLite for local-only operation. See
  [`docs/MIGRATING.md`](docs/MIGRATING.md).
- **Embedder migrated to standalone module.** Embedding code lives in
  [`go-embedding`](https://github.com/matthewjhunter/go-embedding) (v0.4.6
  at time of release). `ollama.go` removed; `openai.go` added; both are
  superseded by the external module.
- **Embedder is env-driven.** `MEMSTORE_EMBED_BACKEND`,
  `MEMSTORE_EMBED_BASE_URL`, `MEMSTORE_EMBED_MODEL` (with `EMBEDDING_*`
  fallbacks). `AppConfig.Model` removed.
- **Generator endpoint separable from embedder.** New `MEMSTORE_GEN_URL`
  and `MEMSTORE_GEN_MODEL` for chat/extraction endpoints distinct from
  embeddings.
- **Persona is per-request.** Defaults to the OS username; no longer
  required in daemon config.
- **Fact content capped at 8000 chars at the DB layer** (V2 migration).
  Application-layer validation existed; the schema check is the wall
  behind the wall after a 50 KB fact poisoned the embed queue.
- **Embed queue is per-fact, not batched.** A batched call lets one
  poisoned input stall the entire queue. Per-fact serializes failures.
- **Recall ranking:** confidence-weighted feedback, project-surface
  boost, IDF thresholding, low-relevance cutoff (relative to top result),
  symbol-fact demotion, cross-project summary filtering.
- **Session summaries** structured as a JSON envelope with explicit scope
  and strict `json_schema` enforcement.
- **Summary corpus cap lifted** from 32 KB to 120 KB.
- **PostCompact hook** logs every invocation; gates `/exit` on
  uncompacted long sessions (later removed; see Removed).
- **Hooks** moved into `cmd/memstore/hooks/` with install-time
  placeholders; installed by `memstore setup`.
- **Recall hook timeout** raised from 3s to 4.5s to accommodate
  cross-encoder rerank latency.
- **Dependencies:** MCP Go SDK upgraded through 1.4.0/1.4.1/1.5.0/1.6.0;
  pgx/v5 5.9.x; modernc.org/sqlite 1.50.0; pgvector-go updated.
- **Go toolchain** bumped to 1.25.10 across releases for stdlib CVE
  fixes.

### Deprecated

- `metadata.related_facts` JSON convention. Use explicit links via
  `memory_link` / `memory_get_links` instead. Old writes are not
  migrated automatically; query paths ignore the JSON field.

### Removed

- **`memory_learn` tool** and the entire codebase-ingestion subsystem.
- **`memory_check_drift` tool** and the drift-detection surface
  (`source_files` metadata convention, `GitRunner`, `Config.RepoPaths`,
  inline drift warning in `memory_get_context`).
- **SQLite mode in `memstored`.** The daemon is Postgres-only. SQLite
  remains available for the local CLI binary.
- **`AppConfig.Model`** field. Replaced by env-driven embedder config.
- **Post-session hook orchestration.** The compact-before-exit gate and
  related machinery were proven unnecessary and removed.
- **Embed-call batching in the queue.** Per-fact only.

### Fixed

- Session transcript upload race resolved via per-session state files.
- Nil embedder panic in daemon mode.
- Cross-encoder rerank silently degrading on oversized documents (the
  ubatch-overflow bug; see #67/#68).
- pgstore V3 quarantine columns prevent permanently-failing facts from
  consuming embed-queue cycles forever.
- Session store migration catches `duplicate_table` (42P07) alongside
  `duplicate_object`.
- Setup `--force` no longer clobbers user config.
- Hooks registered to `settings.json` (not `settings.local.json`) so
  they version with the project.

### Security

- Tokens stored as SHA-256 hashes; plaintext shown once at issue.
- Constant-time comparison on token verification
  (`crypto/subtle.ConstantTimeCompare`).
- Native TLS 1.2+ (1.3 recommended) on the daemon; optional mTLS.
- Stdlib-only CA in `internal/caetl` for self-signed bootstrap.
- MCP Go SDK 1.4.1 fixes GO-2026-4773 and GO-2026-4770.
- Go toolchain bumped to 1.25.7/1.25.8/1.25.9/1.25.10 across the cycle
  for stdlib CVE fixes (GO-2026-4601, GO-2026-4602, others).

### Notice

**Memstore is single-user by deployment, not by enforcement.** The
`Identity` plumbing exists end-to-end on the request path, but no read
or write path filters by user yet. Two clients with two different tokens
see the same facts. v0.4.0 is the milestone where the enforcement
catches up to the architecture. Until then, don't deploy memstore as a
shared multi-user service. *(Resolved in 0.4.0, above.)*

## [0.2.0] - 2026-02-18

The polished portfolio release. Test coverage reporting, CI pipeline
template, README rewrite, hook examples for Claude Code session-start
integration.

### Added

- Test coverage reporting via Codecov.
- CI pipeline + template infrastructure; Go toolchain bumped to 1.25.
- README rewritten as a portfolio piece.
- Architecture documentation under `docs/`.
- `memstore` CLI with `tasks`, `store`, `list` subcommands.
- `SearchFTS` interface method and `memstore search` subcommand.
- Claude Code hook examples for session-start integration.
- Explicit graph links between facts (schema V7).
- `UserPromptSubmit` hook and slash commands for automatic retrieval.

## [0.1.0] - 2025

Initial public release. SQLite-backed fact store with hybrid FTS5 +
vector search, supersession chains, namespace isolation, MCP server with
the original CRUD tool set.

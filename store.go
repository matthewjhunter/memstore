package memstore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

// MaxContentLength bounds Fact.Content. Enforced at the DB level by both
// pgstore and the HTTP client.
//
// It used to be sized against the embedding model's context window, because a
// fact was one vector over its whole content and anything longer was silently
// truncated. Chunking removed that constraint: content past the chunk target is
// split rather than clipped, so length no longer costs coverage. What remains
// is an ordinary sanity bound on a single fact -- a fact this long is usually a
// document that wants the document corpus instead.
const MaxContentLength = 8000

// ScreenMode selects how the model half of injection screening participates in writes.
//
// The regex screen is not part of this choice: it runs inline on every write in every
// mode, and nothing enters the store without it.
type ScreenMode string

const (
	// ScreenModeOff runs no model screen. Regex is the whole screen and a clean write
	// is readable immediately. The default, and the only sensible setting where no
	// screening worker runs.
	ScreenModeOff ScreenMode = "off"

	// ScreenModeObserve screens with the model but gates nothing. Writes are readable
	// at once and the verdict lands in the findings table.
	//
	// This is what to run before enforcing: it produces the model's opinion on real
	// traffic with no user-visible change, so a false-positive rate can be measured on
	// live writes rather than guessed at.
	ScreenModeObserve ScreenMode = "observe"

	// ScreenModeGate holds writes unreadable until the model clears them, and blocks
	// what the policy rejects.
	//
	// Note the latency this introduces: a fact is invisible from the moment it is
	// written until the worker screens it -- one tick plus one model call, so roughly
	// 30-60s at the default interval. That is harmless for a store read minutes or
	// sessions later, and will break anything that writes a fact and reads it back
	// immediately, tests especially.
	ScreenModeGate ScreenMode = "gate"
)

// ParseScreenMode validates a mode string, defaulting an empty value to off.
func ParseScreenMode(s string) (ScreenMode, error) {
	switch ScreenMode(strings.ToLower(strings.TrimSpace(s))) {
	case "", ScreenModeOff:
		return ScreenModeOff, nil
	case ScreenModeObserve:
		return ScreenModeObserve, nil
	case ScreenModeGate:
		return ScreenModeGate, nil
	default:
		return "", fmt.Errorf("memstore: unknown screen mode %q (want off, observe, or gate)", s)
	}
}

// ScreenDetectMode is what the regex screen does when a fact trips it.
//
// The two edges fail differently, which is why read and write are configured
// separately rather than sharing one setting.
//
// A blocked *write* fails loudly: the writer gets ErrScreenRejected and can rephrase.
// That is a cheap fix, and it leaves the corpus safer by construction rather than
// relying on fencing to defang the content at read time.
//
// A blocked *read* fails silently: the memory stops appearing and nobody finds out.
// So reads should demand more evidence than writes -- see DefaultDetectReadScore --
// and the number withheld has to stay answerable (DetectWithheldCount).
type ScreenDetectMode string

const (
	// ScreenDetectAllow lets the content through. For a deployment where the
	// false-positive cost outweighs the risk, or one relying on fencing alone.
	ScreenDetectAllow ScreenDetectMode = "allow"

	// ScreenDetectWarn lets the content through and records the score, so a rate can
	// be measured on live traffic before enforcing. On the read edge this is the
	// measurement instrument: nobody has data on how a read bar behaves over time,
	// and fencing already bounds the risk while it is gathered.
	ScreenDetectWarn ScreenDetectMode = "warn"

	// ScreenDetectBlock refuses. The default on both edges.
	ScreenDetectBlock ScreenDetectMode = "block"
)

// ParseScreenDetectMode validates a mode string, defaulting an empty value to block.
func ParseScreenDetectMode(s string) (ScreenDetectMode, error) {
	switch ScreenDetectMode(strings.ToLower(strings.TrimSpace(s))) {
	case "", ScreenDetectBlock:
		return ScreenDetectBlock, nil
	case ScreenDetectWarn:
		return ScreenDetectWarn, nil
	case ScreenDetectAllow:
		return ScreenDetectAllow, nil
	default:
		return "", fmt.Errorf("memstore: unknown detect mode %q (want allow, warn, or block)", s)
	}
}

// DefaultDetectReadScore is the score at which a read is withheld, and it is
// deliberately above the write threshold.
//
// airlock combines evidence per category as 100*(1 - product of (1 - weight)), with a
// high-severity hit weighted 0.80. So a score of exactly 80 is one high-severity rule
// and nothing else; 86 is that plus a medium-severity hit in another category, and 96
// is two independent high hits. The bar here therefore means "a high-severity hit
// corroborated by at least a medium one".
//
// That is not arbitrary. Scanning the live corpus -- 5,790 active facts -- found 3
// scoring 80 and nothing at all between 1 and 79. All three were false positives, and
// two were among the most operationally valuable facts in the store: a design decision
// record and a debugging runbook. Blocking reads at 80 would have withheld them
// silently and caught nothing.
const DefaultDetectReadScore = 86

// ScreenState is a fact's position in the injection-screening lifecycle.
//
// Screening runs asynchronously: a write lands durable but unreadable, and a
// background worker decides its fate afterwards. This value is what makes
// "unreadable" true, and it is enforced in SQL on every fact read rather than by a
// caller-supplied option. Unlike OnlyActive, which callers legitimately turn off to
// inspect superseded history, there is no query that may see unscreened content.
type ScreenState string

const (
	// ScreenPending is a write awaiting its screen. Not readable.
	ScreenPending ScreenState = "pending"

	// ScreenClean passed screening. Readable.
	ScreenClean ScreenState = "clean"

	// ScreenBlocked failed screening. Not readable. The row is retained rather than
	// deleted so a block can be reviewed and, if it turns out to be a false
	// positive, released.
	ScreenBlocked ScreenState = "blocked"

	// ScreenAbandoned could not be screened after repeated attempts. Not readable.
	// The content is kept for review but never served and never retried -- see the
	// worker's MaxAttempts.
	ScreenAbandoned ScreenState = "abandoned"

	// ScreenScreening passed the regex screen and is readable, with a model screen
	// still outstanding. Readable.
	//
	// This is observe mode: the model verdict is recorded as a finding but gates
	// nothing, so a write is never held out of reads waiting for it. It satisfies the
	// rule that nothing enters unscreened -- regex screened it -- while producing the
	// model's opinion on live traffic at no cost to availability.
	//
	// It provides no protection FROM the model screen. A fact the model would rate 10
	// is readable the whole time. That is the trade being made deliberately: this mode
	// exists to measure, not to defend.
	ScreenScreening ScreenState = "screening"

	// ScreenRegexClean passed the regex screen with no model screen available.
	// Readable.
	//
	// This is a weaker guarantee than ScreenClean and is recorded as its own state so
	// nothing pretends otherwise: regex is defeated by paraphrase, so a regex-clean
	// fact has been checked against known phrasings and nothing more. It exists
	// because the alternative in a model-less deployment is admitting content with no
	// screen at all, and a weak screen beats none.
	ScreenRegexClean ScreenState = "regex-clean"

	// ScreenGrandfathered predates screening. Readable.
	//
	// Facts already in the store when screening was introduced are readable on
	// arrival. The alternative -- defaulting the existing corpus to pending -- would
	// make every memory disappear the moment the migration ran and stay gone for
	// hours while the backlog drained, which is a worse failure than the one
	// screening prevents. They stay distinguishable from ScreenClean precisely
	// because they have not actually been checked, and the backfill works through
	// them.
	ScreenGrandfathered ScreenState = "grandfathered"
)

// DetectReadableSQL is the read filter for the regex score, ANDed onto every fact
// query alongside the screening-state filter.
//
// An unrecorded score is NULL, and NULL means *not yet computed*, not hostile.
// Treating it as blocked would withhold the entire corpus the moment the column
// landed -- the same failure grandfathering exists to avoid -- so unscored facts read
// normally until a backfill scores them.
//
// It is a WHERE clause rather than a filter in Go for two reasons: running detect on
// every fact on every read costs ~389us per fact and rescans unchanged content
// forever, and dropping rows after the query silently under-delivers MaxResults.
func DetectReadableSQL(prefix string, threshold int) string {
	if threshold <= 0 {
		return ""
	}
	return fmt.Sprintf(" AND (%[1]sdetect_score IS NULL OR %[1]sdetect_score < %[2]d)", prefix, threshold)
}

// ScreenReadableSQL returns the predicate restricting a query to readable facts.
// prefix is the table alias including its dot ("f." in joined queries), or "".
//
// This is appended unconditionally wherever facts are selected, next to the namespace
// filter. Pairing it with namespace is deliberate: namespace is the one predicate
// every fact query already has, so "did you filter the namespace?" and "did you filter
// unscreened content?" become the same question, and a new query cannot quietly
// acquire one without the other.
//
// The states are inlined rather than parameterized because this string is concatenated
// into queries built with positional placeholders, where injecting extra arguments
// would renumber everything after it. They are compile-time constants, not input.
func ScreenReadableSQL(prefix string) string {
	return " AND " + prefix + "screen_state IN ('clean','regex-clean','grandfathered','screening')"
}

// ScreenNotRejectedSQL matches facts that have not been rejected -- readable ones and
// those still awaiting a verdict, but not blocked or abandoned.
//
// This is for the internal paths that should act on a fact before it is readable:
// embedding it so it is searchable the moment it clears, and the duplicate check,
// which must see a pending write to avoid queueing the same content twice. Neither
// returns content to a caller.
func ScreenNotRejectedSQL(prefix string) string {
	return " AND " + prefix + "screen_state NOT IN ('blocked','abandoned')"
}

// Fact represents a single factual claim in the knowledge store.
type Fact struct {
	ID              int64
	Namespace       string          // partition key; set automatically by the store on insert
	UserID          int64           `json:"UserID,omitempty"` // owning user; set automatically from the store's resolved identity
	Content         string          // the factual claim
	Subject         string          // topic of the fact (not ownership -- see UserID)
	Category        string          // freeform: "character", "preference", "identity", etc.
	Kind            string          // structural type: convention | failure_mode | invariant | pattern | decision | trigger | task | ""
	Subsystem       string          // optional project subsystem (e.g. "feeds", "auth"); scopes facts within a subject
	Metadata        json.RawMessage // domain-specific extensions (nullable)
	SupersededBy    *int64          // points to replacing fact
	SupersededAt    *time.Time      // when supersession occurred
	ConfirmedCount  int             // explicit "I verified this is accurate" count
	LastConfirmedAt *time.Time      // when last confirmed
	UseCount        int             // auto-incremented when retrieved via an explicit search
	LastUsedAt      *time.Time      // when last retrieved by search
	InjectCount     int             // auto-incremented when surfaced by recall injection
	LastInjectedAt  *time.Time      // when last injected
	// Embedding is daemon-side only and never crosses the API: the client's
	// embedding methods are no-ops, transfer re-embeds after import, and a
	// vector per fact dwarfs the fact. nil until computed.
	Embedding []float32 `json:"-"`
	CreatedAt time.Time
}

// MetadataFilter applies a condition on a JSON metadata field.
// The Key is a top-level field name in the metadata JSON object.
// Supported operators: "=", "!=", "<", "<=", ">", ">=".
// Value is compared using SQLite's json_extract(); rows with NULL
// metadata or missing keys are excluded by comparison semantics
// unless IncludeNull is set.
type MetadataFilter struct {
	Key         string // JSON field name (e.g., "chapter", "is_draft")
	Op          string // comparison operator
	Value       any    // value to compare against
	IncludeNull bool   // if true, also match rows where Key is absent or metadata is NULL
}

// RerankMode selects how a second-stage cross-encoder rerank score is fused
// into the final ranking. A threshold (SearchOpts.RerankThreshold) applies
// independently in every enabled mode.
type RerankMode string

const (
	// RerankOff disables reranking. The zero value, so rerank is opt-in.
	RerankOff RerankMode = ""
	// RerankBalanced fuses rerank with the first-stage score:
	// Combined = RerankWeight*rerank + (1-RerankWeight)*firstStage. The first
	// stage (FTS + vector) still votes, so a strong keyword/semantic/feedback
	// signal can outweigh a middling rerank score.
	RerankBalanced RerankMode = "balanced"
	// RerankDominant makes the cross-encoder authoritative for ordering: the
	// rerank score is the rank key, with the first-stage score only breaking
	// ties. Best when the first stage surfaces wrong facts.
	RerankDominant RerankMode = "dominant"
	// RerankGate leaves the first-stage order intact and uses rerank only to
	// filter: it reorders nothing, but RerankThreshold still drops low-relevance
	// facts. Smallest behavioral change; attacks false positives, not ordering.
	RerankGate RerankMode = "gate"
)

// Enabled reports whether the mode triggers reranking. "off" (any case) and the
// empty string are disabled.
func (m RerankMode) Enabled() bool {
	switch strings.ToLower(string(m)) {
	case "", "off":
		return false
	default:
		return true
	}
}

// ParseRerankMode validates and normalizes a mode string (case-insensitive).
// "" and "off" map to RerankOff; an unknown value is an error.
func ParseRerankMode(s string) (RerankMode, error) {
	switch m := RerankMode(strings.ToLower(strings.TrimSpace(s))); m {
	case RerankOff, "off":
		return RerankOff, nil
	case RerankBalanced, RerankDominant, RerankGate:
		return m, nil
	default:
		return RerankOff, fmt.Errorf("memstore: unknown rerank mode %q (want off|balanced|dominant|gate)", s)
	}
}

// SearchOpts controls search behavior.
type SearchOpts struct {
	MaxResults      int                      // default 20
	Subject         string                   // filter by subject (empty = all)
	Category        string                   // filter (empty = all)
	Kind            string                   // filter by kind (empty = all)
	Subsystem       string                   // filter by subsystem (empty = all)
	OnlyActive      bool                     // exclude superseded
	AllNamespaces   bool                     // search across all namespaces (ignores Namespaces field)
	Namespaces      []string                 // search only these namespaces; empty means the store's own namespace
	MetadataFilters []MetadataFilter         // filter on metadata JSON fields
	CreatedAfter    *time.Time               // exclude facts created before this time
	CreatedBefore   *time.Time               // exclude facts created after this time
	DecayHalfLife   time.Duration            // if >0, default exponential time decay for combined scores
	CategoryDecay   map[string]time.Duration // per-category half-life overrides; 0 = no decay for that category
	FTSWeight       float64                  // default 0.6
	VecWeight       float64                  // default 0.4
	// RerankMode selects the second-stage rerank fusion algorithm. Empty (or
	// RerankOff) disables rerank entirely -- the engine never calls the reranker
	// unless a mode is set, so callers that don't want rerank (e.g. background
	// extraction) simply leave it off. Requires a reranker on the store.
	RerankMode RerankMode
	// RerankCandidates is how many top first-stage results are sent to the
	// reranker for rescoring; 0 uses the default (40) when rerank is enabled.
	// Larger pools improve recall at the cost of per-query rerank latency.
	RerankCandidates int
	// RerankWeight is rerank's share of the fused score in RerankBalanced mode,
	// in [0,1]: Combined = RerankWeight*rerankScore + (1-RerankWeight)*firstStage.
	// 0 uses the default (0.7). Ignored by RerankDominant and RerankGate.
	RerankWeight float64
	// RerankDocBytes, when > 0, truncates each candidate document to this many
	// bytes before the cross-encoder scores it (passed through as the reranker's
	// MaxDocumentBytes). Rerank latency is superlinear in document length, so
	// this is the per-call latency lever; 0 falls back to the reranker model's
	// registered budget. Truncation ranks on each document's lead content.
	RerankDocBytes int
	// RerankThreshold is the relevance floor: a reranked fact whose normalized
	// [0,1] rerank score falls below it is dropped -- the "don't surface wrong
	// context" filter. It applies in every rerank mode and only when rerank
	// actually ran (a degraded backend never filters, so an outage cannot empty
	// the result set). Facts outside the reranked pool are excluded when a
	// threshold is set, since the reranker never vouched for them.
	//
	// It is a pointer because nil and 0 mean different things. nil is "the
	// caller expressed no opinion", and the receiving side supplies its own
	// configured floor; 0 is "no floor", which is what memory_rerank_settings
	// documents threshold 0 to mean. While this was a plain float64 the two were
	// the same value, which was harmless only as long as the default was also
	// zero -- the moment a default floor existed, no caller could turn it off
	// (#163).
	RerankThreshold *float64
	// RerankStats, when non-nil, receives what the floor dropped. It is an
	// out-parameter rather than a return value so that reporting costs no change
	// to the Store interface: SearchOpts is copied by value, but the pointer
	// survives the copy, so every backend routing through ScoreResults fills it
	// in without knowing it exists.
	RerankStats *RerankStats
}

// SearchResult holds a fact with its relevance scores.
type SearchResult struct {
	Fact     Fact
	FTSScore float64
	VecScore float64
	// RerankScore is the reranker's normalized [0,1] relevance for this fact,
	// set only when a reranker rescored it; 0 otherwise.
	RerankScore float64
	Combined    float64
}

// QueryOpts controls filtering for List queries.
type QueryOpts struct {
	Subject         string           // filter by subject (empty = all)
	Category        string           // filter by category (empty = all)
	Kind            string           // filter by kind (empty = all)
	Subsystem       string           // filter by subsystem (empty = all)
	OnlyActive      bool             // exclude superseded
	Namespaces      []string         // list only these namespaces; empty means the store's own namespace
	MetadataFilters []MetadataFilter // filter on metadata JSON fields
	CreatedAfter    *time.Time       // exclude facts created before this time
	CreatedBefore   *time.Time       // exclude facts created after this time
	Limit           int              // max results (0 = no limit)
	IDs             []int64          // fetch only these specific fact IDs (empty = no filter)

	// ExcludeKinds leaves out facts of these kinds. It is a filter like the
	// others, applied before Offset and Limit, so a caller that hides a kind
	// still gets full pages.
	ExcludeKinds []string

	// SortKey names the column to order by, one of ListSortKeys; empty means
	// "id". SortDesc reverses it. Whatever the key, the id is appended as a
	// tie-break in the same direction, so the order is total and a page
	// boundary that falls inside a run of equal values neither repeats nor
	// skips a row. Null values (a fact never used has no last_used_at) sort
	// last in both directions.
	SortKey  string
	SortDesc bool

	// Offset skips this many rows of the sorted, filtered list. Paging is by
	// offset rather than keyset: it works unchanged for every sort key, at the
	// cost that a row inserted or re-sorted between two page fetches can shift
	// its neighbours across the boundary.
	Offset int
}

// listSortKeys is the closed set of columns List can order by. A key is looked
// up, never interpolated: each backend maps these names to its own ORDER BY
// text.
var listSortKeys = []string{"id", "created_at", "subject", "category", "kind", "use_count", "last_used_at"}

// ListSortKeys returns the sort keys QueryOpts.SortKey accepts.
func ListSortKeys() []string { return slices.Clone(listSortKeys) }

// Window selects a contiguous run of an ordered list: skip Offset rows, then
// return at most Limit. The zero Window is the whole list. A store applies it
// in the query, so the rows outside the window are never read.
//
// Every method that takes one orders its result totally, which is what makes
// an offset mean the same thing from one call to the next.
type Window struct {
	Limit  int // max rows (0 = no limit)
	Offset int // rows to skip (0 = from the start); negative is an error
}

// HistoryEntry wraps a Fact with its position in a supersession chain.
type HistoryEntry struct {
	Fact        Fact
	Position    int // 0-based, oldest first
	ChainLength int
}

// LinkDirection controls which edges are returned by GetLinks.
type LinkDirection int

const (
	// LinkOutbound returns edges where the fact is the source, plus bidirectional
	// edges where the fact is the target (i.e. all edges traversable FROM this fact).
	LinkOutbound LinkDirection = iota
	// LinkInbound returns edges where the fact is the target, plus bidirectional
	// edges where the fact is the source (i.e. all edges that can reach this fact).
	LinkInbound
	// LinkBoth returns all edges that touch this fact regardless of directionality.
	LinkBoth
)

// Link is a directed graph edge between two facts.
type Link struct {
	ID            int64
	SourceID      int64
	TargetID      int64
	LinkType      string          // e.g. "passage", "event", "entrance", "reference"
	Bidirectional bool            // if true, traversable in both directions
	Label         string          // human-readable description
	Metadata      json.RawMessage // domain-specific properties (nullable)
	CreatedAt     time.Time
}

// Store provides fact storage with hybrid FTS5+vector search.
// ErrNotFound is reported by id-targeted operations when no row matches the id
// in the caller's scope: Delete, Confirm, UpdateMetadata, DeleteLink,
// UpdateLink, Supersede, History by id, and LinkFacts naming an endpoint that
// does not exist. History is the one read in that list -- it is id-targeted, so
// a caller can miss with it the same way (#172).
//
// It exists so callers can tell a caller mistake from a store failure. The MCP
// layer reports the two on different channels -- a bad id is invalid_input,
// an outage is IsError -- and without a sentinel every miss reads as an outage
// (#165). Wrap it with %w rather than returning it bare, so the message keeps
// naming the id that missed.
var ErrNotFound = errors.New("not found")

// ErrConflict is reported when an operation is well-formed and names a row that
// exists, but the stored state does not allow it. Today that is one case:
// Delete of a fact that superseded another, which would leave the older fact
// pointing at nothing. The message names the fact in the way, so the caller can
// act on it; delete that one first.
//
// Like ErrNotFound it marks a caller's mistake rather than a store failure, and
// it is wrapped with %w for the same reason. Over HTTP it is a 409.
var ErrConflict = errors.New("conflicts with stored state")

// ErrNotPermitted is reported by StoreScoper when it declines to issue a
// handle carrying authority the principal does not have. It is deliberately
// distinct from ErrNotFound: nothing was looked for and nothing was missing --
// the caller asked for a capability it may not hold, and was refused before any
// operation was attempted.
var ErrNotPermitted = errors.New("not permitted")

// Relevance-floor telemetry headers, carried on the /v1/search response. They
// ride on the response rather than in it because /v1/search returns a bare JSON
// array and is a documented public surface: wrapping it in an envelope to carry
// two numbers would break every existing consumer (#170).
//
// They live here, not in httpapi, so the client can name them without importing
// the server package.
const (
	RerankDroppedHeader    = "X-Memstore-Rerank-Dropped"
	RerankTopDroppedHeader = "X-Memstore-Rerank-Top-Dropped"
)

// RerankStats reports what the relevance floor removed from a search. It is
// filled in only when SearchOpts.RerankStats points at one.
//
// The floor is only as trustworthy as the number behind it, and the default was
// calibrated from a handful of queries. Without this a floor set too high is
// indistinguishable from a store that holds little on the subject -- results
// simply do not appear, and nothing says why (#170).
type RerankStats struct {
	// Dropped is how many reranked facts scored below the floor.
	Dropped int
	// TopDropped is the highest rerank score among them, or 0 when none were
	// dropped. It is the number that makes Dropped actionable: several facts
	// missing by a hair says the floor is too high, several missing by three
	// orders of magnitude says it is doing its job.
	TopDropped float64
}

// FactBreakdown holds per-dimension counts of active facts. Each map is keyed
// by the dimension value and holds the number of active facts carrying it.
type FactBreakdown struct {
	Subjects   map[string]int `json:"subjects"`
	Categories map[string]int `json:"categories"`
	Kinds      map[string]int `json:"kinds"`
}

type Store interface {
	// Writes
	Insert(ctx context.Context, f Fact) (int64, error)
	InsertBatch(ctx context.Context, facts []Fact) error
	Supersede(ctx context.Context, oldID, newID int64) error
	Confirm(ctx context.Context, id int64) error
	Touch(ctx context.Context, ids []int64) error // bump use_count for retrieved facts
	Delete(ctx context.Context, id int64) error
	// UpdateMetadata merges a patch into the fact's existing metadata JSON.
	// Keys with non-nil values are set; keys with nil values are deleted.
	// Does not trigger FTS re-index or re-embedding.
	UpdateMetadata(ctx context.Context, id int64, patch map[string]any) error

	// Reads
	Get(ctx context.Context, id int64) (*Fact, error)
	List(ctx context.Context, opts QueryOpts) ([]Fact, error)
	BySubject(ctx context.Context, subject string, onlyActive bool) ([]Fact, error)
	Exists(ctx context.Context, content, subject string) (bool, error)
	ActiveCount(ctx context.Context) (int64, error)
	// Breakdown returns per-subject, per-category, and per-kind counts of
	// active facts, aggregated in the database. Callers that only need the
	// histogram must not pull whole rows to build it: memory_status did, and
	// on a 5,791-fact store that shipped every content field and embedding
	// across the wire to produce three small maps (#150). Facts with an empty
	// kind are omitted from Kinds.
	Breakdown(ctx context.Context) (FactBreakdown, error)
	// History returns the supersession chain for a fact. If id > 0, it walks
	// the chain containing that fact. If subject is non-empty (and id == 0),
	// it returns all facts for that subject ordered by creation time.
	History(ctx context.Context, id int64, subject string) ([]HistoryEntry, error)
	// HistoryPage is History restricted to a Window. Position and ChainLength
	// still describe the whole chain, not the window: the entry at Offset has
	// Position == Offset.
	HistoryPage(ctx context.Context, id int64, subject string, w Window) ([]HistoryEntry, error)

	// Hybrid search (FTS5 + vector); requires an embedder.
	Search(ctx context.Context, query string, opts SearchOpts) ([]SearchResult, error)
	// SearchBatch shares a single batched embedding call across queries.
	SearchBatch(ctx context.Context, queries []string, opts SearchOpts) ([][]SearchResult, error)
	// SearchFTS performs FTS5-only search without requiring an embedder.
	// Results are ranked by BM25 score. Useful when Ollama is unavailable
	// or when low-latency retrieval is required (e.g. hook contexts).
	SearchFTS(ctx context.Context, query string, opts SearchOpts) ([]SearchResult, error)

	// ListSubsystems returns all distinct non-empty subsystem values,
	// optionally filtered by subject (empty = all subjects).
	ListSubsystems(ctx context.Context, subject string) ([]string, error)
	// SubsystemsPage is ListSubsystems restricted to a Window.
	SubsystemsPage(ctx context.Context, subject string, w Window) ([]string, error)

	// Embedding pipeline
	NeedingEmbedding(ctx context.Context, limit int) ([]Fact, error)
	SetEmbedding(ctx context.Context, id int64, emb []float32) error
	// SetFactVectors replaces a fact's vectors, and is the write path for a
	// chunked embedding. It is atomic: the chunk rows and the fact row's
	// whole-fact marker are written together, so the two cannot diverge.
	// Passing no chunks clears the fact's vectors entirely.
	SetFactVectors(ctx context.Context, id int64, v FactVectors) error
	// FactChunks returns a fact's chunk vectors in ordinal order.
	FactChunks(ctx context.Context, id int64) ([]FactChunk, error)
	// MarkEmbedFailed quarantines a fact whose embedding failed permanently
	// so NeedingEmbedding stops returning it. reason is stored for diagnostics.
	MarkEmbedFailed(ctx context.Context, id int64, reason string) error
	EmbedFacts(ctx context.Context, batchSize int) (int, error)

	// Links -- explicit graph edges between facts.
	// LinkFacts creates a directed edge from sourceID to targetID.
	// If bidirectional is true, the edge is traversable in both directions.
	// linkType is a short discriminator string (e.g. "passage", "event").
	// label is a human-readable description of the edge (may be empty).
	// metadata holds domain-specific properties (may be nil).
	LinkFacts(ctx context.Context, sourceID, targetID int64, linkType string, bidirectional bool, label string, metadata map[string]any) (int64, error)
	// GetLink retrieves a single link by ID. Returns (nil, nil) when no link
	// with that ID is visible in the caller's scope (absent, or owned by another
	// user) -- matching Get's not-found contract. A non-nil error signals a real
	// failure (query/scan), never a plain miss.
	GetLink(ctx context.Context, linkID int64) (*Link, error)
	// GetLinks returns edges touching factID filtered by direction.
	// If linkTypes is non-empty, only edges with a matching link_type are returned.
	GetLinks(ctx context.Context, factID int64, direction LinkDirection, linkTypes ...string) ([]Link, error)
	// LinksPage is GetLinks restricted to a Window, in id order.
	LinksPage(ctx context.Context, factID int64, direction LinkDirection, w Window, linkTypes ...string) ([]Link, error)
	// UpdateLink patches the label and/or metadata of an existing link.
	// Pass an empty label to leave it unchanged. Metadata keys with nil values are deleted.
	UpdateLink(ctx context.Context, linkID int64, label string, metadata map[string]any) error
	// DeleteLink removes a link by ID.
	DeleteLink(ctx context.Context, linkID int64) error

	Close() error
}

// Store is the union of the capability interfaces. Backends implement it whole;
// request handlers should hold the narrowest handle that does what they need,
// obtained from a StoreScoper. These assertions keep the union honest: a method
// added to Store but omitted from every capability interface fails to compile
// here rather than quietly becoming unreachable through a typed handle.
var (
	_ WritableStore = (Store)(nil)
	_ EmbedStore    = (Store)(nil)
)

// UserScoper is implemented by backends that support per-user scoping.
// ForUser returns a store whose every read and write is scoped to the
// given user. Backends without multi-user support do not
// implement it.
type UserScoper interface {
	ForUser(userID int64) (Store, error)
}

// TermCounter is optionally implemented by stores that support IDF-based
// keyword extraction. TermDocCounts returns the document frequency for each
// term and the total number of active documents in the store's namespace.
type TermCounter interface {
	TermDocCounts(ctx context.Context, terms []string) (counts map[string]int, totalDocs int, err error)
}

// Generator produces text completions from a prompt.
type Generator interface {
	Generate(ctx context.Context, prompt string) (string, error)
	// Model returns the model identifier used for generation (e.g. "qwen2.5:7b").
	Model() string
}

// JSONGenerator is optionally implemented by generators that support
// structured JSON output mode for more reliable parsing.
type JSONGenerator interface {
	Generator
	GenerateJSON(ctx context.Context, prompt string) (string, error)
}

// JSONSchemaGenerator is optionally implemented by generators that support
// schema-constrained JSON output (OpenAI structured outputs / json_schema).
// Stronger than json_object: enums, required fields, and additionalProperties
// constraints can be enforced server-side, eliminating whole classes of
// format-lapse failure. Whether the constraint is actually enforced depends
// on the upstream model and proxy; even when treated as a hint it tightens
// generation noticeably.
type JSONSchemaGenerator interface {
	Generator
	// GenerateJSONSchema asks the model to return JSON matching the given
	// schema. name is a short identifier passed through to the API (used by
	// some providers for caching and telemetry). schema is a JSON Schema
	// object (typically map[string]any).
	GenerateJSONSchema(ctx context.Context, prompt, name string, schema any) (string, error)
}

// InjectionRecorder is implemented by stores that can record recall
// injections. It is deliberately NOT part of Store.
//
// Only the daemon calls it, on its own local store, from handleRecall -- the
// one place that knows which facts were injected. Putting it on Store would
// oblige httpclient to implement it and require an endpoint no client would
// ever call, so it stays an optional capability that the concrete backends
// provide and handleRecall type-asserts for.
//
// The reason this lives server-side at all is that every previous attempt to
// record usage lived in a client -- a hook, or a model-initiated tool call --
// and each one silently stopped: context_injections went quiet in May 2026,
// context_feedback in June, and confirmed_count is zero across the corpus.
// A signal the daemon derives from its own work cannot drift out of use.
type InjectionRecorder interface {
	RecordInjection(ctx context.Context, ids []int64) error
}

// NeighborLinker is implemented by a store that can link a fact to its
// nearest neighbours. The embed queue calls it after embedding a batch,
// because until a fact has a vector there is nothing to compare it against.
//
// This exists because auto-linking used to happen in exactly one place, the
// session extraction path, so a fact stored through memory_store was born
// with no links and never acquired any -- roughly a quarter of the corpus,
// about seven new orphans a day. A store that does not implement it simply
// keeps that behaviour.
type NeighborLinker interface {
	LinkNeighbors(ctx context.Context, factIDs []int64, pol SimilarityPolicy, maxPerFact int) (int, error)
}

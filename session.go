package memstore

import (
	"context"
	"os"
	"path/filepath"
	"time"
)

// ProjectNameFromCWD walks up from cwd looking for a .git directory and
// returns the base name of that directory. Falls back to filepath.Base(cwd)
// when no .git is found, and "unknown" for empty input.
//
// Used by both the daemon (to attribute extracted summaries) and clients
// (Claude Code hooks, in particular) to derive a stable project subject
// from a session's working directory.
func ProjectNameFromCWD(cwd string) string {
	if cwd == "" {
		return "unknown"
	}
	dir := cwd
	for {
		if _, err := os.Stat(filepath.Join(dir, ".git")); err == nil {
			return filepath.Base(dir)
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}
	return filepath.Base(cwd)
}

// ProjectAliasesFromCWD returns the other name the repo containing cwd may go
// by: the directory that holds the repo root, which under ~/git/<account>/<repo>
// is the owning account or org. Tasks are often filed under that name -- every
// open osg task says "oldschoolgamers". Outside a repo it returns nil: the
// parent of a working area such as ~/job-search is the home directory, which
// names no project.
func ProjectAliasesFromCWD(cwd string) []string {
	if cwd == "" {
		return nil
	}
	dir := filepath.Clean(cwd)
	for {
		if _, err := os.Stat(filepath.Join(dir, ".git")); err == nil {
			parent := filepath.Dir(dir)
			if parent == dir {
				return nil
			}
			return []string{filepath.Base(parent)}
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return nil
		}
		dir = parent
	}
}

// SessionArchive describes one stored raw transcript: where the file is and
// what was put there. See docs/session-archive.md.
type SessionArchive struct {
	SessionID   string
	Path        string // relative to the transcript directory; empty when no file is kept
	StoredBytes int64  // size of the file as stored (compressed)
	RawBytes    int64  // size of the transcript itself
	SHA256      string // hex, of the transcript itself
}

// ExpiredArchive names a stored transcript that retention has outlived.
type ExpiredArchive struct {
	ID        int64
	UserID    int64
	SessionID string
}

// SessionTurn is a single user or assistant text turn extracted from a
// Claude Code JSONL transcript.
type SessionTurn struct {
	SessionID string
	UUID      string
	TurnIndex int
	Role      string // "user" or "assistant"
	Content   string
	CWD       string
	CreatedAt time.Time
}

// ContextHint is a proactively retrieved context suggestion produced by the
// Ollama pipeline and consumed by the next UserPromptSubmit hook injection.
type ContextHint struct {
	ID              int64              `json:"id"`
	SessionID       string             `json:"session_id"`
	CWD             string             `json:"cwd"` // working directory of the generating session, for cross-session lookup
	TurnIndex       int                `json:"turn_index"`
	HintText        string             `json:"hint_text"`
	RefIDs          []string           `json:"ref_ids"`          // selected candidate fact IDs (positives)
	RetrievedIDs    []string           `json:"retrieved_ids"`    // all candidate fact IDs before selection (positives + negatives)
	CandidateScores map[string]float64 `json:"candidate_scores"` // {fact_id_str: vec_score} for all candidates
	SearchQuery     string             `json:"search_query"`     // query used for the Searcher stage
	RankerVersion   string             `json:"ranker_version"`   // pipeline version at generation time
	Relevance       float64            `json:"relevance"`
	Desirability    float64            `json:"desirability"`
	CreatedAt       time.Time          `json:"created_at"`
	ConsumedAt      *time.Time         `json:"consumed_at,omitempty"`
}

// RefType constants for ContextFeedback and RecordInjection.
const (
	RefTypeFact = "fact" // a memstore fact ID
	RefTypeTurn = "turn" // a session turn UUID
	RefTypeHint = "hint" // a context_hints row ID
)

// Injection channels: the path by which a ref reached a session. Each
// context_injections row carries one, so exposure can be counted per channel
// (docs/citation-feedback.md, step 3). A ref keeps the channel that showed it
// first.
const (
	ChannelRecall      = "recall"       // the prompt hook's per-prompt recall
	ChannelHint        = "hint"         // a context hint the prompt hook injected
	ChannelFileTrigger = "file_trigger" // facts a file trigger loaded on Read or Edit
	ChannelStartup     = "startup"      // the startup task list
)

// ValidChannel reports whether c is one of the injection channels.
func ValidChannel(c string) bool {
	switch c {
	case ChannelRecall, ChannelHint, ChannelFileTrigger, ChannelStartup:
		return true
	}
	return false
}

// InjectionClaimer records, in one call, the refs one channel showed a session
// and returns those that were new to it, in the order given. A ref is new until
// some channel has recorded it for the session.
type InjectionClaimer interface {
	ClaimInjections(ctx context.Context, sessionID, channel, refType string, refIDs []string) ([]string, error)
}

// ContextFeedback is a rating from Claude on a piece of injected context.
// Score is +1 (useful) or -1 (not useful). One rating per ref per session.
type ContextFeedback struct {
	RefID     string // fact ID or session_turn UUID
	RefType   string // RefTypeFact, RefTypeTurn, or RefTypeHint
	SessionID string
	Score     int // +1 or -1
	Reason    string
}

// FeedbackStore is the minimal interface required to record context feedback.
// httpclient.Client implements this, allowing memstore-mcp to use memory_rate_context
// without a full SessionStore.
type FeedbackStore interface {
	RecordFeedback(ctx context.Context, fb ContextFeedback) error
}

// FeedbackStat is the aggregate feedback signal for a single ref.
type FeedbackStat struct {
	Avg    float64 // age-weighted mean of recorded scores ([-1, +1])
	Count  int     // number of recorded ratings, not decayed
	Weight float64 // sum of the ratings' age weights; see FeedbackHalfLife
}

// FeedbackHalfLife is how long a rating takes to lose half its weight in recall
// scoring (#161).
//
// Without decay, ratings applied at full strength forever: the auto-rater went
// quiet for two months, and facts rated in the spring stayed demoted with nothing
// able to lift them. Thirty days is about the length of a project phase, and a
// rating from a month ago describes a project that has since moved on.
// Modelled on production on 2026-09-10, it took facts demoted below 0.9x from
// 535 of 631 rated to 333; sixty days kept 472, most of them on spring ratings.
const FeedbackHalfLife = 30 * 24 * time.Hour

// FeedbackScorer returns aggregate feedback stats in bulk.
// Used by recall scoring to boost or demote facts based on historical usefulness.
// Count enables confidence-weighted scoring -- a single rating shouldn't carry
// the same weight as consistent ratings across many sessions.
type FeedbackScorer interface {
	FeedbackScores(ctx context.Context, refIDs []string, refType string) (map[string]FeedbackStat, error)
}

// SessionUserScoper is implemented by session stores that support per-user
// scoping. ForUser returns a session store whose reads and writes are scoped
// to the given user. userID must be positive.
type SessionUserScoper interface {
	ForUser(userID int64) (SessionStore, error)
}

// ExtractRun is one session's extraction outcome, recorded so the rates
// that decide design questions -- how often a restated fact is dropped as a
// duplicate (#160) -- are a query rather than a log grep that resets on
// every restart.
type ExtractRun struct {
	SessionID  string
	CWD        string
	Project    string
	Inserted   int
	Superseded int
	Duplicates int
	Linked     int
	Errors     int
	CreatedAt  time.Time
}

// ExtractRunStats aggregates ExtractRun rows over a window.
type ExtractRunStats struct {
	Runs       int
	Inserted   int
	Superseded int
	Duplicates int
	Linked     int
	Errors     int
}

// ExtractRunRecorder is implemented by a session store that keeps per-session
// extraction counters. The extract queue records through it when its hint
// store offers it; a store without it simply keeps the log line.
type ExtractRunRecorder interface {
	RecordExtractRun(ctx context.Context, run ExtractRun) error
}

// TaskSelection is one call to the task selector: which tasks it chose, out
// of how many, for what project. Recorded to answer a question the heuristic
// cannot answer about itself -- whether the same few tasks hold the slots
// session after session because they genuinely matter, or only because
// nothing in HeuristicScore demotes a task for having been passed over.
//
// It records what was *shown*, not what was done about it. A task selected
// fifty times is a task fifty sessions declined to act on, which is the
// signal an age term would be a proxy for.
type TaskSelection struct {
	CWD       string
	Project   string
	Selector  string
	Eligible  int     // tasks matching the filters, before truncation
	TaskIDs   []int64 // chosen, in the order shown
	CreatedAt time.Time
}

// TaskSelectionCount is how often one task was selected in a window.
type TaskSelectionCount struct {
	TaskID int64
	Times  int
	Share  float64 // fraction of all slots in the window
}

// TaskSelectionStats aggregates TaskSelection rows over a window. Concentration
// is the question: TopShare near 1 means a handful of tasks own every slot and
// the ranking never turns over; spread across many DistinctTasks means it does.
type TaskSelectionStats struct {
	Selections    int                  // calls to the selector
	Slots         int                  // task-appearances across those calls
	DistinctTasks int                  // how many different tasks were ever shown
	TopShare      float64              // share of slots held by the top 5 tasks
	Top           []TaskSelectionCount // most-shown first
}

// TaskSelectionRecorder is implemented by a session store that keeps a log of
// selections. The select handler records through it when the store offers it;
// a store without it selects exactly as before and keeps no history.
type TaskSelectionRecorder interface {
	RecordTaskSelection(ctx context.Context, sel TaskSelection) error
}

// SessionStore persists Claude Code session data: turns, hints, injections, and feedback.
type SessionStore interface {
	// SaveTurns upserts session turns (idempotent on session_id+uuid).
	SaveTurns(ctx context.Context, sessionID string, turns []SessionTurn) error
	// SaveHook appends a raw Stop hook payload.
	SaveHook(ctx context.Context, payload []byte) error

	// StoreHint stores a context hint produced by the Ollama pipeline.
	StoreHint(ctx context.Context, hint ContextHint) (int64, error)
	// GetPendingHints returns unconsumed hints matching sessionID or cwd (OR semantics).
	// Either may be empty; at least one should be non-empty. Results are ordered by
	// relevance×desirability descending.
	GetPendingHints(ctx context.Context, sessionID, cwd string) ([]ContextHint, error)
	// PendingHintsPage is GetPendingHints restricted to a Window. The order
	// is best first, with the hint id breaking ties so that it is total.
	PendingHintsPage(ctx context.Context, sessionID, cwd string, w Window) ([]ContextHint, error)
	// MarkHintConsumed marks a hint as consumed so it is not re-injected.
	MarkHintConsumed(ctx context.Context, hintID int64) error

	// RecordInjection records that a ref was injected into a session (dedup log).
	// rank is the 0-based position of the item in the candidate list; -1 if unknown.
	RecordInjection(ctx context.Context, sessionID, refID, refType string, rank int) error
	// WasInjected returns true if refID+refType was already injected this session.
	WasInjected(ctx context.Context, sessionID, refID, refType string) (bool, error)

	// RecordFeedback stores Claude's rating of an injected context item.
	RecordFeedback(ctx context.Context, fb ContextFeedback) error
}

package pgstore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/matthewjhunter/memstore"
)

// SessionStore persists Claude Code session events to PostgreSQL.
// It is independent of PostgresStore -- it manages its own tables.
//
// Every instance carries a userID resolved at construction from
// memstore_meta['default_user']. ForUser returns a cheap clone scoped
// to a different user; ServiceScope returns a clone with userID 0 that
// omits the user predicate on reads and is intended for cross-user
// maintenance operations only (writes would violate NOT NULL on user_id).
type SessionStore struct {
	pool   *pgxpool.Pool
	userID int64
}

// NewSessionStore creates a SessionStore, runs its migrations, and resolves
// the default user from memstore_meta. The default user must already exist
// (recorded by the facts-layer migration or 'memstore admin tier3-init')
// unless all session tables are empty, in which case userID stays 0 until
// ForUser is called.
func NewSessionStore(ctx context.Context, pool *pgxpool.Pool) (*SessionStore, error) {
	s := &SessionStore{pool: pool}
	if err := s.migrate(ctx); err != nil {
		return nil, err
	}
	uid, err := resolveSessionUser(ctx, pool)
	if err != nil {
		return nil, fmt.Errorf("session store: resolving user: %w", err)
	}
	s.userID = uid
	return s, nil
}

// resolveSessionUser reads the default_user from memstore_meta and returns
// the user's id from memstore_users. Returns 0 (no-op predicate) if
// memstore_meta has no default_user entry AND all session tables are empty --
// this handles the case where the session store is initialized before the
// facts layer has seeded identity (e.g. in tests). If there is no default
// user but session data exists, it returns the same tier3-init error the
// facts layer uses.
func resolveSessionUser(ctx context.Context, pool *pgxpool.Pool) (int64, error) {
	var name string
	err := pool.QueryRow(ctx, `SELECT value FROM memstore_meta WHERE key = 'default_user'`).Scan(&name)
	if err == pgx.ErrNoRows || (err == nil && name == "") {
		// No default user recorded. Safe to proceed as userID=0 only if
		// all session tables are empty.
		hasData, derr := hasSessionData(ctx, pool)
		if derr != nil {
			return 0, fmt.Errorf("checking for session data: %w", derr)
		}
		if hasData {
			return 0, ErrNoDefaultUser
		}
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("reading default_user: %w", err)
	}

	var id int64
	if err := pool.QueryRow(ctx,
		`SELECT id FROM memstore_users WHERE name = $1 LIMIT 1`,
		name,
	).Scan(&id); err != nil {
		return 0, fmt.Errorf("looking up user %q: %w", name, err)
	}
	return id, nil
}

// UserID returns the user ID this store is scoped to. 0 means service scope
// (no user predicate). Exposed so tests and admin tooling can pass the
// resolved default-user ID to ForUser.
func (s *SessionStore) UserID() int64 { return s.userID }

// SessionStore supports per-user scoping.
var _ memstore.SessionUserScoper = (*SessionStore)(nil)

// ForUser returns a cheap clone of the session store scoped to the given
// user. Every read and write the clone performs carries the owner predicate
// for userID. userID must be positive.
func (s *SessionStore) ForUser(userID int64) (memstore.SessionStore, error) {
	if userID <= 0 {
		return nil, fmt.Errorf("pgstore: SessionStore.ForUser: invalid user id %d", userID)
	}
	c := *s
	c.userID = userID
	return &c, nil
}

// ServiceScope returns a clone of the session store with NO user predicate.
// Reads span all users; writes are invalid (user_id NOT NULL would fire).
// Intended for cross-user maintenance (BackfillFeedback, UnratedFactSessions).
func (s *SessionStore) ServiceScope() *SessionStore {
	c := *s
	c.userID = 0
	return &c
}

// userClause returns an SQL fragment and appended args for the user predicate.
// When userID is 0 (service scope) it returns an empty string and the args
// unchanged so callers can unconditionally append the result.
//
//	where, args := s.userClause("AND", args)
//	query += where
func (s *SessionStore) userClause(conjunction string, args []any) (string, []any) {
	if s.userID == 0 {
		return "", args
	}
	args = append(args, s.userID)
	return fmt.Sprintf(" %s user_id = $%d", conjunction, len(args)), args
}

func (s *SessionStore) migrate(ctx context.Context) error {
	// Phase 1: create tables, columns, and indexes. This includes adding the
	// user_id column (nullable for now) so the fail-loud check and backfill in
	// phase 2 have something to operate on.
	baseStmts := []string{
		`CREATE TABLE IF NOT EXISTS session_turns (
			id         BIGSERIAL PRIMARY KEY,
			session_id TEXT NOT NULL,
			uuid       TEXT NOT NULL,
			turn_index INT NOT NULL,
			role       TEXT NOT NULL,
			content    TEXT NOT NULL,
			cwd        TEXT NOT NULL DEFAULT '',
			created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			UNIQUE(session_id, uuid)
		)`,
		`CREATE INDEX IF NOT EXISTS idx_session_turns_session ON session_turns(session_id)`,
		`CREATE INDEX IF NOT EXISTS idx_session_turns_cwd ON session_turns(cwd)`,
		`CREATE INDEX IF NOT EXISTS idx_session_turns_created ON session_turns(created_at)`,
		// Add cwd column to existing tables that predate this migration.
		`ALTER TABLE session_turns ADD COLUMN IF NOT EXISTS cwd TEXT NOT NULL DEFAULT ''`,

		`CREATE TABLE IF NOT EXISTS session_hooks (
			id         BIGSERIAL PRIMARY KEY,
			session_id TEXT NOT NULL,
			cwd        TEXT NOT NULL DEFAULT '',
			payload    JSONB NOT NULL,
			created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)`,
		`CREATE INDEX IF NOT EXISTS idx_session_hooks_session ON session_hooks(session_id)`,

		`CREATE TABLE IF NOT EXISTS context_hints (
			id               BIGSERIAL PRIMARY KEY,
			session_id       TEXT NOT NULL,
			cwd              TEXT NOT NULL DEFAULT '',
			turn_index       INT NOT NULL DEFAULT 0,
			hint_text        TEXT NOT NULL,
			ref_ids          JSONB NOT NULL DEFAULT '[]',
			retrieved_ids    JSONB NOT NULL DEFAULT '[]',
			candidate_scores JSONB NOT NULL DEFAULT '{}',
			search_query     TEXT NOT NULL DEFAULT '',
			ranker_version   TEXT NOT NULL DEFAULT '',
			relevance        FLOAT NOT NULL DEFAULT 0,
			desirability     FLOAT NOT NULL DEFAULT 0,
			created_at       TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			consumed_at      TIMESTAMPTZ
		)`,
		`ALTER TABLE context_hints ADD COLUMN IF NOT EXISTS cwd TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE context_hints ADD COLUMN IF NOT EXISTS retrieved_ids JSONB NOT NULL DEFAULT '[]'`,
		`ALTER TABLE context_hints ADD COLUMN IF NOT EXISTS candidate_scores JSONB NOT NULL DEFAULT '{}'`,
		`ALTER TABLE context_hints ADD COLUMN IF NOT EXISTS search_query TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE context_hints ADD COLUMN IF NOT EXISTS ranker_version TEXT NOT NULL DEFAULT ''`,
		`CREATE INDEX IF NOT EXISTS idx_context_hints_session ON context_hints(session_id) WHERE consumed_at IS NULL`,
		`CREATE INDEX IF NOT EXISTS idx_context_hints_cwd ON context_hints(cwd) WHERE consumed_at IS NULL`,

		`CREATE TABLE IF NOT EXISTS context_injections (
			id          BIGSERIAL PRIMARY KEY,
			session_id  TEXT NOT NULL,
			ref_id      TEXT NOT NULL,
			ref_type    TEXT NOT NULL,
			rank        INT NOT NULL DEFAULT -1,
			injected_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			UNIQUE(session_id, ref_id, ref_type)
		)`,
		`ALTER TABLE context_injections ADD COLUMN IF NOT EXISTS rank INT NOT NULL DEFAULT -1`,
		`CREATE INDEX IF NOT EXISTS idx_context_injections_session ON context_injections(session_id)`,
		// channel: the path a ref reached the session by (docs/citation-feedback.md).
		// Before the column, recall wrote the fact rows and the prompt hook the
		// hint rows, so a row's ref type names its channel.
		`ALTER TABLE context_injections ADD COLUMN IF NOT EXISTS channel TEXT NOT NULL DEFAULT ''`,
		`UPDATE context_injections SET channel = CASE ref_type WHEN 'fact' THEN 'recall' ELSE ref_type END WHERE channel = ''`,

		`CREATE TABLE IF NOT EXISTS context_feedback (
			id         BIGSERIAL PRIMARY KEY,
			ref_id     TEXT NOT NULL,
			ref_type   TEXT NOT NULL,
			session_id TEXT NOT NULL,
			score      INT NOT NULL,
			reason     TEXT NOT NULL DEFAULT '',
			created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			UNIQUE(ref_id, ref_type, session_id)
		)`,
		// Backward compatibility: add constraint to tables that predate this migration.
		// PostgreSQL raises 42710 (duplicate_object) for a pre-existing constraint name,
		// but may also raise 42P07 (duplicate_table) in some versions -- catch both.
		`DO $$ BEGIN
			ALTER TABLE context_feedback ADD CONSTRAINT uq_context_feedback_ref_session UNIQUE (ref_id, ref_type, session_id);
		EXCEPTION WHEN duplicate_object OR duplicate_table THEN NULL;
		END $$`,
		`CREATE INDEX IF NOT EXISTS idx_context_feedback_ref ON context_feedback(ref_id, ref_type)`,
		`CREATE INDEX IF NOT EXISTS idx_context_feedback_session ON context_feedback(session_id)`,

		// --- 012a: add user_id column to all five session tables ---
		// The column is added nullable here; phase 2 backfills it and phase 3
		// applies NOT NULL once it is guaranteed null-free.
		`ALTER TABLE session_turns      ADD COLUMN IF NOT EXISTS user_id BIGINT`,
		`ALTER TABLE session_hooks      ADD COLUMN IF NOT EXISTS user_id BIGINT`,
		`ALTER TABLE context_hints      ADD COLUMN IF NOT EXISTS user_id BIGINT`,
		`ALTER TABLE context_injections ADD COLUMN IF NOT EXISTS user_id BIGINT`,
		`ALTER TABLE context_feedback   ADD COLUMN IF NOT EXISTS user_id BIGINT`,
	}
	for _, stmt := range baseStmts {
		if _, err := s.pool.Exec(ctx, stmt); err != nil {
			return fmt.Errorf("session store migrate: %w\nstatement: %s", err, stmt)
		}
	}

	// Phase 2: resolve the default user and backfill existing rows. If session
	// data exists but no default user can be resolved, fail loudly HERE -- before
	// the unguarded SET NOT NULL in phase 3 would otherwise either error on a
	// null-bearing column or (if masked) leave a half-migrated table.
	if err := s.backfillSessionUser(ctx); err != nil {
		return err
	}

	// Phase 3: apply NOT NULL, FK, indexes, and unique-key widening. SET NOT NULL
	// is unguarded: the column is now guaranteed null-free (fresh/empty DB, or
	// backfilled in phase 2) and SET NOT NULL is a no-op on an already-NOT-NULL
	// column, so re-runs are safe and a genuine failure surfaces clearly.
	constraintStmts := []string{
		// extract_runs is newer than the user_id migration and so is created
		// with the column and its FK from the start: no backfill to sequence.
		`CREATE TABLE IF NOT EXISTS extract_runs (
			id         BIGSERIAL PRIMARY KEY,
			session_id TEXT NOT NULL,
			user_id    BIGINT NOT NULL REFERENCES memstore_users(id) ON DELETE RESTRICT,
			cwd        TEXT NOT NULL DEFAULT '',
			project    TEXT NOT NULL DEFAULT '',
			inserted   INT NOT NULL DEFAULT 0,
			superseded INT NOT NULL DEFAULT 0,
			duplicates INT NOT NULL DEFAULT 0,
			linked     INT NOT NULL DEFAULT 0,
			errors     INT NOT NULL DEFAULT 0,
			created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)`,
		`CREATE INDEX IF NOT EXISTS idx_extract_runs_created ON extract_runs(created_at)`,
		`CREATE INDEX IF NOT EXISTS idx_extract_runs_session ON extract_runs(session_id)`,

		// task_selections, like extract_runs, postdates the user_id migration
		// and is created with the column and FK from the start.
		`CREATE TABLE IF NOT EXISTS task_selections (
			id         BIGSERIAL PRIMARY KEY,
			user_id    BIGINT NOT NULL REFERENCES memstore_users(id) ON DELETE RESTRICT,
			cwd        TEXT NOT NULL DEFAULT '',
			project    TEXT NOT NULL DEFAULT '',
			selector   TEXT NOT NULL DEFAULT '',
			eligible   INT NOT NULL DEFAULT 0,
			task_ids   BIGINT[] NOT NULL DEFAULT '{}',
			created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)`,
		`CREATE INDEX IF NOT EXISTS idx_task_selections_created ON task_selections(created_at)`,

		// fact_citations holds the [fact N] citations read out of session
		// transcripts (docs/citation-feedback.md). Created with user_id and its
		// FK from the start, like the tables above. No FK to memstore_facts: a
		// citation is a record of what happened, and stays one after its fact
		// is superseded or deleted.
		`CREATE TABLE IF NOT EXISTS fact_citations (
			id         BIGSERIAL PRIMARY KEY,
			user_id    BIGINT NOT NULL REFERENCES memstore_users(id) ON DELETE RESTRICT,
			session_id TEXT NOT NULL,
			fact_id    BIGINT NOT NULL,
			turn_uuid  TEXT NOT NULL DEFAULT '',
			cited_at   TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			UNIQUE (user_id, session_id, fact_id)
		)`,
		`CREATE INDEX IF NOT EXISTS idx_fact_citations_fact ON fact_citations(fact_id)`,

		// The session archive (docs/session-archive.md). session_archives is
		// one row per session whose raw transcript was uploaded; the two
		// tables under it are derived from that transcript and replaced
		// whole on every upload, so they cascade from it. All three are
		// created with user_id and its FK from the start.
		`CREATE TABLE IF NOT EXISTS session_archives (
			id               BIGSERIAL PRIMARY KEY,
			user_id          BIGINT NOT NULL REFERENCES memstore_users(id) ON DELETE RESTRICT,
			session_id       TEXT NOT NULL,
			path             TEXT NOT NULL DEFAULT '',
			stored_bytes     BIGINT NOT NULL DEFAULT 0,
			raw_bytes        BIGINT NOT NULL DEFAULT 0,
			sha256           TEXT NOT NULL DEFAULT '',
			lines            INT NOT NULL DEFAULT 0,
			bad_lines        INT NOT NULL DEFAULT 0,
			title            TEXT NOT NULL DEFAULT '',
			cwd              TEXT NOT NULL DEFAULT '',
			started_at       TIMESTAMPTZ,
			ended_at         TIMESTAMPTZ,
			compactions      INT NOT NULL DEFAULT 0,
			parser_version   INT NOT NULL DEFAULT 0,
			first_uploaded_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			last_uploaded_at  TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			removed_at       TIMESTAMPTZ,
			UNIQUE (user_id, session_id)
		)`,
		`CREATE INDEX IF NOT EXISTS idx_session_archives_started ON session_archives(started_at)`,
		`CREATE TABLE IF NOT EXISTS session_segments (
			id                BIGSERIAL PRIMARY KEY,
			archive_id        BIGINT NOT NULL REFERENCES session_archives(id) ON DELETE CASCADE,
			user_id           BIGINT NOT NULL REFERENCES memstore_users(id) ON DELETE RESTRICT,
			ordinal           INT NOT NULL,
			first_line        INT NOT NULL,
			last_line         INT NOT NULL,
			start_offset      BIGINT NOT NULL,
			end_offset        BIGINT NOT NULL,
			started_at        TIMESTAMPTZ,
			ended_at          TIMESTAMPTZ,
			after_compaction  INT,
			before_compaction INT,
			UNIQUE (archive_id, ordinal)
		)`,
		// A compaction summary in full. The compaction fact is the searchable
		// handle for it, and a fact is capped at memstore.MaxContentLength;
		// real summaries run to several times that, so the whole text lives
		// here and the fact holds as much as fits.
		`CREATE TABLE IF NOT EXISTS session_compactions (
			id           BIGSERIAL PRIMARY KEY,
			archive_id   BIGINT NOT NULL REFERENCES session_archives(id) ON DELETE CASCADE,
			user_id      BIGINT NOT NULL REFERENCES memstore_users(id) ON DELETE RESTRICT,
			ordinal      INT NOT NULL,
			summary      TEXT NOT NULL DEFAULT '',
			summary_uuid TEXT NOT NULL DEFAULT '',
			format       TEXT NOT NULL DEFAULT '',
			trigger      TEXT NOT NULL DEFAULT '',
			pre_tokens   INT NOT NULL DEFAULT 0,
			compacted_at TIMESTAMPTZ,
			first_line   INT NOT NULL DEFAULT 0,
			last_line    INT NOT NULL DEFAULT 0,
			UNIQUE (archive_id, ordinal)
		)`,
		`CREATE TABLE IF NOT EXISTS session_tool_calls (
			id            BIGSERIAL PRIMARY KEY,
			archive_id    BIGINT NOT NULL REFERENCES session_archives(id) ON DELETE CASCADE,
			user_id       BIGINT NOT NULL REFERENCES memstore_users(id) ON DELETE RESTRICT,
			call_id       TEXT NOT NULL DEFAULT '',
			name          TEXT NOT NULL DEFAULT '',
			input         JSONB,
			line          INT NOT NULL,
			called_at     TIMESTAMPTZ,
			segment       INT,
			sidechain     BOOLEAN NOT NULL DEFAULT FALSE,
			has_result    BOOLEAN NOT NULL DEFAULT FALSE,
			is_error      BOOLEAN NOT NULL DEFAULT FALSE,
			result_line   INT NOT NULL DEFAULT 0,
			result_offset BIGINT NOT NULL DEFAULT 0,
			result_bytes  INT NOT NULL DEFAULT 0
		)`,
		`CREATE INDEX IF NOT EXISTS idx_session_tool_calls_archive ON session_tool_calls(archive_id)`,
		`CREATE INDEX IF NOT EXISTS idx_session_tool_calls_name ON session_tool_calls(user_id, name)`,

		// NOT NULL (unguarded -- see phase 3 note above).
		`ALTER TABLE session_turns      ALTER COLUMN user_id SET NOT NULL`,
		`ALTER TABLE session_hooks      ALTER COLUMN user_id SET NOT NULL`,
		`ALTER TABLE context_hints      ALTER COLUMN user_id SET NOT NULL`,
		`ALTER TABLE context_injections ALTER COLUMN user_id SET NOT NULL`,
		`ALTER TABLE context_feedback   ALTER COLUMN user_id SET NOT NULL`,

		// FK constraints.
		`DO $$ BEGIN
			ALTER TABLE session_turns ADD CONSTRAINT fk_session_turns_user
				FOREIGN KEY (user_id) REFERENCES memstore_users(id) ON DELETE RESTRICT;
		EXCEPTION WHEN duplicate_object THEN NULL;
		END $$`,
		`DO $$ BEGIN
			ALTER TABLE session_hooks ADD CONSTRAINT fk_session_hooks_user
				FOREIGN KEY (user_id) REFERENCES memstore_users(id) ON DELETE RESTRICT;
		EXCEPTION WHEN duplicate_object THEN NULL;
		END $$`,
		`DO $$ BEGIN
			ALTER TABLE context_hints ADD CONSTRAINT fk_context_hints_user
				FOREIGN KEY (user_id) REFERENCES memstore_users(id) ON DELETE RESTRICT;
		EXCEPTION WHEN duplicate_object THEN NULL;
		END $$`,
		`DO $$ BEGIN
			ALTER TABLE context_injections ADD CONSTRAINT fk_context_injections_user
				FOREIGN KEY (user_id) REFERENCES memstore_users(id) ON DELETE RESTRICT;
		EXCEPTION WHEN duplicate_object THEN NULL;
		END $$`,
		`DO $$ BEGIN
			ALTER TABLE context_feedback ADD CONSTRAINT fk_context_feedback_user
				FOREIGN KEY (user_id) REFERENCES memstore_users(id) ON DELETE RESTRICT;
		EXCEPTION WHEN duplicate_object THEN NULL;
		END $$`,

		// Indexes on user_id.
		`CREATE INDEX IF NOT EXISTS idx_session_turns_user      ON session_turns(user_id)`,
		`CREATE INDEX IF NOT EXISTS idx_session_hooks_user      ON session_hooks(user_id)`,
		`CREATE INDEX IF NOT EXISTS idx_context_hints_user      ON context_hints(user_id)`,
		`CREATE INDEX IF NOT EXISTS idx_context_injections_user ON context_injections(user_id)`,
		`CREATE INDEX IF NOT EXISTS idx_context_feedback_user   ON context_feedback(user_id)`,

		// Widen unique constraints to include user_id. Drop the old narrow
		// constraints first (idempotent: exception on missing), then add the
		// wide ones. The add must catch BOTH duplicate_object (42710) and
		// duplicate_table (42P07): adding a UNIQUE constraint creates a backing
		// index of the same name, so a re-run raises 42P07 ("relation already
		// exists"), not 42710 -- see the matching guard at uq_context_feedback_ref_session
		// above. Catching only duplicate_object made every restart abort here,
		// disabling the session store and extract queue.
		//
		//    session_turns: was UNIQUE(session_id, uuid)
		`DO $$ BEGIN
			ALTER TABLE session_turns DROP CONSTRAINT IF EXISTS session_turns_session_id_uuid_key;
		EXCEPTION WHEN undefined_object THEN NULL;
		END $$`,
		`DO $$ BEGIN
			ALTER TABLE session_turns ADD CONSTRAINT uq_session_turns_user_session_uuid
				UNIQUE (user_id, session_id, uuid);
		EXCEPTION WHEN duplicate_object OR duplicate_table THEN NULL;
		END $$`,

		//    context_injections: was UNIQUE(session_id, ref_id, ref_type)
		`DO $$ BEGIN
			ALTER TABLE context_injections DROP CONSTRAINT IF EXISTS context_injections_session_id_ref_id_ref_type_key;
		EXCEPTION WHEN undefined_object THEN NULL;
		END $$`,
		`DO $$ BEGIN
			ALTER TABLE context_injections ADD CONSTRAINT uq_context_injections_user_session_ref
				UNIQUE (user_id, session_id, ref_id, ref_type);
		EXCEPTION WHEN duplicate_object OR duplicate_table THEN NULL;
		END $$`,

		//    context_feedback: was UNIQUE(ref_id, ref_type, session_id) via named constraint
		`DO $$ BEGIN
			ALTER TABLE context_feedback DROP CONSTRAINT uq_context_feedback_ref_session;
		EXCEPTION WHEN undefined_object THEN NULL;
		END $$`,
		`DO $$ BEGIN
			ALTER TABLE context_feedback DROP CONSTRAINT IF EXISTS context_feedback_ref_id_ref_type_session_id_key;
		EXCEPTION WHEN undefined_object THEN NULL;
		END $$`,
		`DO $$ BEGIN
			ALTER TABLE context_feedback ADD CONSTRAINT uq_context_feedback_user_ref_session
				UNIQUE (user_id, ref_id, ref_type, session_id);
		EXCEPTION WHEN duplicate_object OR duplicate_table THEN NULL;
		END $$`,
	}
	for _, stmt := range constraintStmts {
		if _, err := s.pool.Exec(ctx, stmt); err != nil {
			return fmt.Errorf("session store migrate: %w\nstatement: %s", err, stmt)
		}
	}
	return nil
}

// backfillSessionUser resolves the default user and stamps it onto any session
// rows whose user_id is still NULL. It is the fail-loud gate before the
// unguarded SET NOT NULL in migrate's phase 3:
//
//   - If a default user resolves, every NULL user_id row is backfilled to it.
//   - If NO default user resolves but session rows exist, it returns the
//     tier3-init error so the operator seeds identity before the column is made
//     NOT NULL. (On the daemon path the facts-layer store has already recorded
//     the default user, so this never fires there.)
//   - If no default user resolves and all session tables are empty, it is a
//     harmless no-op (a fresh DB; the column is trivially null-free).
func (s *SessionStore) backfillSessionUser(ctx context.Context) error {
	var defUID *int64
	err := s.pool.QueryRow(ctx, `
		SELECT id FROM memstore_users
		WHERE name = (SELECT value FROM memstore_meta WHERE key = 'default_user')
		LIMIT 1
	`).Scan(&defUID)
	if err != nil && err != pgx.ErrNoRows {
		return fmt.Errorf("session store migrate: resolving default user: %w", err)
	}

	if defUID == nil {
		// No default user. Only safe if there is no session data to backfill.
		hasData, derr := hasSessionData(ctx, s.pool)
		if derr != nil {
			return fmt.Errorf("session store migrate: checking for session data: %w", derr)
		}
		if hasData {
			return fmt.Errorf("session store migrate: %w", ErrNoDefaultUser)
		}
		return nil
	}

	for _, tbl := range []string{
		"session_turns", "session_hooks", "context_hints",
		"context_injections", "context_feedback",
	} {
		if _, err := s.pool.Exec(ctx,
			`UPDATE `+tbl+` SET user_id = $1 WHERE user_id IS NULL`, *defUID,
		); err != nil {
			return fmt.Errorf("session store migrate: backfilling %s.user_id: %w", tbl, err)
		}
	}
	return nil
}

// hasSessionData reports whether any of the five session tables holds a row.
// If a session table does not exist yet (pre-migration DB), Postgres raises
// undefined_table (42P01); that is treated as "no data" so the caller can
// proceed as userID 0 on a fresh DB. This is the single copy of the check --
// both resolveSessionUser and backfillSessionUser route through it.
func hasSessionData(ctx context.Context, pool *pgxpool.Pool) (bool, error) {
	var hasData bool
	// ORed EXISTS, not a UNION of LIMIT-1 selects: Postgres rejects a bare
	// LIMIT before UNION ALL without parenthesizing each leg.
	err := pool.QueryRow(ctx, `
		SELECT EXISTS(SELECT 1 FROM session_turns)
		    OR EXISTS(SELECT 1 FROM session_hooks)
		    OR EXISTS(SELECT 1 FROM context_hints)
		    OR EXISTS(SELECT 1 FROM context_injections)
		    OR EXISTS(SELECT 1 FROM context_feedback)
	`).Scan(&hasData)
	if err != nil {
		if pgErr, ok := errors.AsType[*pgconn.PgError](err); ok && pgErr.Code == "42P01" { // undefined_table
			return false, nil
		}
		return false, err
	}
	return hasData, nil
}

// SaveTurns upserts session turns using a single batched round-trip.
// Stamped-write: stamps user_id = s.userID.
func (s *SessionStore) SaveTurns(ctx context.Context, sessionID string, turns []memstore.SessionTurn) error {
	if len(turns) == 0 {
		return nil
	}
	batch := &pgx.Batch{}
	for _, t := range turns {
		batch.Queue(`
			INSERT INTO session_turns(session_id, uuid, turn_index, role, content, cwd, created_at, user_id)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
			ON CONFLICT (user_id, session_id, uuid) DO NOTHING
		`, sessionID, t.UUID, t.TurnIndex, t.Role, stripNUL(t.Content), t.CWD, t.CreatedAt, s.userID)
	}
	br := s.pool.SendBatch(ctx, batch)
	defer br.Close()
	for _, t := range turns {
		if _, err := br.Exec(); err != nil {
			return fmt.Errorf("save turn %s: %w", t.UUID, err)
		}
	}
	return nil
}

// SaveHook appends a raw Stop hook payload.
// Stamped-write: stamps user_id = s.userID.
// session_id is extracted from the JSON payload (best-effort); user_id is
// stamped from the store's scope, not the payload, since hooks do not carry
// an owner identity.
// RecordExtractRun appends one session's extraction counters. See
// memstore.ExtractRun for why this is a table and not a log line.
func (s *SessionStore) RecordExtractRun(ctx context.Context, run memstore.ExtractRun) error {
	_, err := s.pool.Exec(ctx, `
		INSERT INTO extract_runs(session_id, user_id, cwd, project, inserted, superseded, duplicates, linked, errors)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
	`, run.SessionID, s.userID, run.CWD, run.Project, run.Inserted, run.Superseded, run.Duplicates, run.Linked, run.Errors)
	if err != nil {
		return fmt.Errorf("pgstore: recording extract run for session %s: %w", run.SessionID, err)
	}
	return nil
}

// ExtractRunStats sums the extraction counters recorded since the given
// time, across every user: the question it answers -- is a restated fact
// common enough to be a signal -- is about the deployment, not one user.
func ExtractRunStats(ctx context.Context, pool *pgxpool.Pool, since time.Time) (memstore.ExtractRunStats, error) {
	var st memstore.ExtractRunStats
	err := pool.QueryRow(ctx, `
		SELECT count(*), coalesce(sum(inserted),0), coalesce(sum(superseded),0), coalesce(sum(duplicates),0),
		       coalesce(sum(linked),0), coalesce(sum(errors),0)
		FROM extract_runs WHERE created_at >= $1
	`, since).Scan(&st.Runs, &st.Inserted, &st.Superseded, &st.Duplicates, &st.Linked, &st.Errors)
	if err != nil {
		return st, fmt.Errorf("pgstore: extract run stats: %w", err)
	}
	return st, nil
}

// RecordTaskSelection appends one selector call. Best-effort by contract:
// the caller logs a failure and serves the selection anyway, since losing a
// measurement must never cost a session its tasks.
func (s *SessionStore) RecordTaskSelection(ctx context.Context, sel memstore.TaskSelection) error {
	ids := sel.TaskIDs
	if ids == nil {
		ids = []int64{}
	}
	_, err := s.pool.Exec(ctx, `
		INSERT INTO task_selections(user_id, cwd, project, selector, eligible, task_ids)
		VALUES ($1, $2, $3, $4, $5, $6)
	`, s.userID, sel.CWD, sel.Project, sel.Selector, sel.Eligible, ids)
	if err != nil {
		return fmt.Errorf("pgstore: recording task selection: %w", err)
	}
	return nil
}

// TaskSelectionStats aggregates the selection log over a window, across every
// user: the question -- does the ranking turn over, or do the same few tasks
// hold every slot -- is about the selector, not one caller. topN caps the
// per-task breakdown; TopShare always covers the top five.
func TaskSelectionStats(ctx context.Context, pool *pgxpool.Pool, since time.Time, topN int) (memstore.TaskSelectionStats, error) {
	var st memstore.TaskSelectionStats
	err := pool.QueryRow(ctx, `
		SELECT count(*), coalesce(sum(cardinality(task_ids)), 0)
		FROM task_selections WHERE created_at >= $1
	`, since).Scan(&st.Selections, &st.Slots)
	if err != nil {
		return st, fmt.Errorf("pgstore: task selection stats: %w", err)
	}
	if st.Slots == 0 {
		return st, nil
	}
	rows, err := pool.Query(ctx, `
		SELECT task_id, count(*) AS times
		FROM task_selections, unnest(task_ids) AS task_id
		WHERE created_at >= $1
		GROUP BY task_id
		ORDER BY times DESC, task_id
	`, since)
	if err != nil {
		return st, fmt.Errorf("pgstore: task selection breakdown: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var c memstore.TaskSelectionCount
		if err := rows.Scan(&c.TaskID, &c.Times); err != nil {
			return st, fmt.Errorf("pgstore: task selection breakdown: %w", err)
		}
		c.Share = float64(c.Times) / float64(st.Slots)
		st.DistinctTasks++
		if st.DistinctTasks <= 5 {
			st.TopShare += c.Share
		}
		if topN <= 0 || len(st.Top) < topN {
			st.Top = append(st.Top, c)
		}
	}
	if err := rows.Err(); err != nil {
		return st, fmt.Errorf("pgstore: task selection breakdown: %w", err)
	}
	return st, nil
}

func (s *SessionStore) SaveHook(ctx context.Context, payload []byte) error {
	var hook struct {
		SessionID string `json:"session_id"`
		CWD       string `json:"cwd"`
	}
	json.Unmarshal(payload, &hook) // best-effort
	_, err := s.pool.Exec(ctx, `
		INSERT INTO session_hooks(session_id, cwd, payload, user_id)
		VALUES ($1, $2, $3, $4)
	`, hook.SessionID, hook.CWD, stripNULJSON(payload), s.userID)
	return err
}

// normalizeCWD cleans and normalizes a working directory path so that hints
// stored under one representation are found by equivalent representations.
// Returns empty string unchanged so SQL guards comparing against the empty
// string literal work correctly.
func normalizeCWD(cwd string) string {
	if cwd == "" {
		return ""
	}
	return filepath.Clean(cwd)
}

// StoreHint stores a context hint produced by the Ollama pipeline.
// Stamped-write: stamps user_id = s.userID.
// HintTTL bounds how long an unconsumed hint is served. A hint bridges one
// session to the next; one the prompt hook has not delivered within this
// window is describing a state of the work that no longer exists.
const HintTTL = 14 * 24 * time.Hour

// StoreHint records a hint for the next session in this cwd. A pending hint
// with the same text for the same cwd and user is returned instead of
// duplicated: the Stop hook posts its "store your decisions" nudge once per
// session, and without this every session added another copy that outranked
// every real hint. A consumed hint does not block a new one.
func (s *SessionStore) StoreHint(ctx context.Context, hint memstore.ContextHint) (int64, error) {
	cwd := normalizeCWD(hint.CWD)
	var existing int64
	err := s.pool.QueryRow(ctx, `
		SELECT id FROM context_hints
		WHERE consumed_at IS NULL AND cwd = $1 AND hint_text = $2 AND user_id = $3
		ORDER BY id LIMIT 1
	`, cwd, hint.HintText, s.userID).Scan(&existing)
	if err == nil {
		return existing, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return 0, fmt.Errorf("pgstore: checking for a pending duplicate hint: %w", err)
	}

	refIDs, _ := json.Marshal(hint.RefIDs)
	retrievedIDs, _ := json.Marshal(hint.RetrievedIDs)
	candidateScores, _ := json.Marshal(hint.CandidateScores)
	var id int64
	err = s.pool.QueryRow(ctx, `
		INSERT INTO context_hints(
			session_id, cwd, turn_index, hint_text,
			ref_ids, retrieved_ids, candidate_scores,
			search_query, ranker_version,
			relevance, desirability, user_id
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)
		RETURNING id
	`, hint.SessionID, cwd, hint.TurnIndex, hint.HintText,
		refIDs, retrievedIDs, candidateScores,
		hint.SearchQuery, hint.RankerVersion,
		hint.Relevance, hint.Desirability, s.userID).Scan(&id)
	return id, err
}

func scanHints(rows interface {
	Next() bool
	Scan(...any) error
	Err() error
	Close()
}) ([]memstore.ContextHint, error) {
	defer rows.Close()
	var hints []memstore.ContextHint
	for rows.Next() {
		var h memstore.ContextHint
		var refIDsRaw, retrievedIDsRaw, candidateScoresRaw []byte
		if err := rows.Scan(
			&h.ID, &h.SessionID, &h.CWD, &h.TurnIndex, &h.HintText,
			&refIDsRaw, &retrievedIDsRaw, &candidateScoresRaw,
			&h.SearchQuery, &h.RankerVersion,
			&h.Relevance, &h.Desirability, &h.CreatedAt,
		); err != nil {
			return nil, err
		}
		json.Unmarshal(refIDsRaw, &h.RefIDs)
		json.Unmarshal(retrievedIDsRaw, &h.RetrievedIDs)
		json.Unmarshal(candidateScoresRaw, &h.CandidateScores)
		hints = append(hints, h)
	}
	return hints, rows.Err()
}

// GetPendingHints returns unconsumed hints matching sessionID or cwd (OR semantics),
// ordered by relevance*desirability desc. Either parameter may be empty.
// Scoped-read: filters AND user_id = s.userID when userID != 0.
func (s *SessionStore) GetPendingHints(ctx context.Context, sessionID, cwd string) ([]memstore.ContextHint, error) {
	return s.PendingHintsPage(ctx, sessionID, cwd, memstore.Window{})
}

// PendingHintsPage is GetPendingHints restricted to a window. The hint id
// follows the score in the order, newest first, so that hints with equal
// scores have a fixed place and an offset means the same rows each time.
func (s *SessionStore) PendingHintsPage(ctx context.Context, sessionID, cwd string, w memstore.Window) ([]memstore.ContextHint, error) {
	if w.Offset < 0 {
		return nil, fmt.Errorf("pgstore: pending hints: negative offset %d", w.Offset)
	}
	args := []any{sessionID, normalizeCWD(cwd), HintTTL.String()}
	userWhere, args := s.userClause("AND", args)
	window := ""
	if w.Limit > 0 {
		args = append(args, w.Limit)
		window += fmt.Sprintf(" LIMIT $%d", len(args))
	}
	if w.Offset > 0 {
		args = append(args, w.Offset)
		window += fmt.Sprintf(" OFFSET $%d", len(args))
	}
	rows, err := s.pool.Query(ctx, `
		SELECT id, session_id, cwd, turn_index, hint_text,
		       ref_ids, retrieved_ids, candidate_scores,
		       search_query, ranker_version,
		       relevance, desirability, created_at
		FROM context_hints
		WHERE consumed_at IS NULL
		  AND created_at > now() - $3::interval
		  AND (($1 != '' AND session_id = $1) OR ($2 != '' AND cwd = $2))`+
		userWhere+`
		ORDER BY (relevance * desirability) DESC, id DESC`+window, args...)
	if err != nil {
		return nil, err
	}
	return scanHints(rows)
}

// MarkHintConsumed marks a hint as consumed.
// Scoped-read/mutation: filters AND user_id = s.userID so a user cannot
// consume another user's hint.
func (s *SessionStore) MarkHintConsumed(ctx context.Context, hintID int64) error {
	args := []any{hintID}
	userWhere, args := s.userClause("AND", args)
	_, err := s.pool.Exec(ctx,
		`UPDATE context_hints SET consumed_at = NOW() WHERE id = $1`+userWhere,
		args...,
	)
	return err
}

// RecordInjection records that a ref was injected into a session.
// rank is the 0-based position of the item in the candidate list; -1 if unknown.
// Its callers are recall, which injects facts, and the prompt hook, which
// records the hints it injects, so the channel follows from the ref type; the
// other channels record through ClaimInjections.
// Stamped-write: stamps user_id = s.userID. Ignores conflicts (idempotent).
func (s *SessionStore) RecordInjection(ctx context.Context, sessionID, refID, refType string, rank int) error {
	channel := refType
	if refType == memstore.RefTypeFact {
		channel = memstore.ChannelRecall
	}
	_, err := s.pool.Exec(ctx, `
		INSERT INTO context_injections(session_id, ref_id, ref_type, rank, channel, user_id)
		VALUES ($1, $2, $3, $4, $5, $6)
		ON CONFLICT (user_id, session_id, ref_id, ref_type) DO NOTHING
	`, sessionID, refID, refType, rank, channel, s.userID)
	return err
}

// ClaimInjections records the refs a channel showed a session and returns
// those new to it, in the order given. Each row's rank is the ref's position
// in refIDs. A ref some channel already recorded for the session is left as
// it is, so the first channel to show a ref keeps it.
// Stamped-write: stamps user_id = s.userID.
func (s *SessionStore) ClaimInjections(ctx context.Context, sessionID, channel, refType string, refIDs []string) ([]string, error) {
	var ids []string
	dup := make(map[string]bool, len(refIDs))
	for _, id := range refIDs {
		if !dup[id] {
			dup[id] = true
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return nil, nil
	}
	rows, err := s.pool.Query(ctx, `
		INSERT INTO context_injections(session_id, ref_id, ref_type, rank, channel, user_id)
		SELECT $1, r.ref_id, $2, (r.ord - 1)::int, $3, $4
		FROM unnest($5::text[]) WITH ORDINALITY AS r(ref_id, ord)
		ON CONFLICT (user_id, session_id, ref_id, ref_type) DO NOTHING
		RETURNING ref_id
	`, sessionID, refType, channel, s.userID, ids)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	fresh := make(map[string]bool)
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		fresh[id] = true
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	var out []string
	for _, id := range ids {
		if fresh[id] {
			out = append(out, id)
		}
	}
	return out, nil
}

// WasInjected returns true if refID+refType was already injected this session.
// Scoped-read: filters AND user_id = s.userID when userID != 0.
func (s *SessionStore) WasInjected(ctx context.Context, sessionID, refID, refType string) (bool, error) {
	args := []any{sessionID, refID, refType}
	userWhere, args := s.userClause("AND", args)
	var exists bool
	err := s.pool.QueryRow(ctx,
		`SELECT EXISTS(
			SELECT 1 FROM context_injections
			WHERE session_id=$1 AND ref_id=$2 AND ref_type=$3`+
			userWhere+`
		)`, args...).Scan(&exists)
	return exists, err
}

// RecordFeedback stores Claude's rating of an injected context item.
// Stamped-write: stamps user_id = s.userID. One rating per (user_id, ref_id,
// ref_type, session_id) -- silently ignores duplicates.
func (s *SessionStore) RecordFeedback(ctx context.Context, fb memstore.ContextFeedback) error {
	_, err := s.pool.Exec(ctx, `
		INSERT INTO context_feedback(ref_id, ref_type, session_id, score, reason, user_id)
		VALUES ($1, $2, $3, $4, $5, $6)
		ON CONFLICT (user_id, ref_id, ref_type, session_id) DO NOTHING
	`, fb.RefID, fb.RefType, fb.SessionID, fb.Score, fb.Reason, s.userID)
	return err
}

// GetInjectedFactIDs returns the IDs of facts injected into the given session
// via recall. Used for auto-rating at session end. The other channels' rows are
// exposure records for measurement and are not rated.
// Scoped-read: filters AND user_id = s.userID when userID != 0.
func (s *SessionStore) GetInjectedFactIDs(ctx context.Context, sessionID string) ([]int64, error) {
	args := []any{sessionID}
	userWhere, args := s.userClause("AND", args)
	rows, err := s.pool.Query(ctx,
		`SELECT ref_id::bigint FROM context_injections
		WHERE session_id = $1 AND ref_type = 'fact' AND channel = 'recall'`+
			userWhere+`
		ORDER BY rank ASC`,
		args...,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// GetInjectedHints returns hints injected into the given session via recall.
// Used for auto-rating at session end.
// Scoped-read: filters on ci.user_id when userID != 0.
func (s *SessionStore) GetInjectedHints(ctx context.Context, sessionID string) ([]memstore.ContextHint, error) {
	args := []any{sessionID}
	userWhere := ""
	if s.userID != 0 {
		args = append(args, s.userID)
		userWhere = fmt.Sprintf(" AND ci.user_id = $%d", len(args))
	}
	rows, err := s.pool.Query(ctx,
		`SELECT ch.id, ch.session_id, ch.cwd, ch.turn_index, ch.hint_text,
		       ch.ref_ids, ch.retrieved_ids, ch.candidate_scores,
		       ch.search_query, ch.ranker_version,
		       ch.relevance, ch.desirability, ch.created_at
		FROM context_hints ch
		JOIN context_injections ci
		  ON ci.ref_id = ch.id::text AND ci.ref_type = 'hint'
		WHERE ci.session_id = $1`+
			userWhere+`
		ORDER BY ci.injected_at ASC`,
		args...,
	)
	if err != nil {
		return nil, err
	}
	return scanHints(rows)
}

// FeedbackScores returns the average feedback score and rating count for each
// ref across all sessions. Only refs with feedback data are included.
// Scoped-read: filters AND user_id = s.userID when userID != 0.
// Service-conditional: at userID 0 (service scope) spans all users.
func (s *SessionStore) FeedbackScores(ctx context.Context, refIDs []string, refType string) (map[string]memstore.FeedbackStat, error) {
	if len(refIDs) == 0 {
		return nil, nil
	}
	// Each rating is weighted 0.5^(age / FeedbackHalfLife). The exponent is
	// capped because Postgres raises an underflow error when power() rounds to
	// zero rather than returning it; a thousand half-lives is weight 0 for any
	// purpose.
	args := []any{refIDs, refType, memstore.FeedbackHalfLife.Seconds()}
	userWhere, args := s.userClause("AND", args)
	rows, err := s.pool.Query(ctx,
		`SELECT ref_id,
		        COALESCE(SUM(score * w) / NULLIF(SUM(w), 0), 0)::float8,
		        COUNT(*)::int,
		        SUM(w)::float8
		FROM (
			SELECT ref_id, score,
			       power(0.5, LEAST(EXTRACT(EPOCH FROM (now() - created_at)) / $3, 1000)) AS w
			FROM context_feedback
			WHERE ref_id = ANY($1) AND ref_type = $2`+
			userWhere+`
		) rated
		GROUP BY ref_id`,
		args...,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	stats := make(map[string]memstore.FeedbackStat)
	for rows.Next() {
		var refID string
		var stat memstore.FeedbackStat
		if err := rows.Scan(&refID, &stat.Avg, &stat.Count, &stat.Weight); err != nil {
			return nil, err
		}
		stats[refID] = stat
	}
	return stats, rows.Err()
}

// UnratedFactSessions returns session IDs that have recall fact injections with
// no corresponding feedback. Used by the backfill-feedback command.
// Scoped-read: filters AND ci.user_id = s.userID when userID != 0.
// Service-conditional: at userID 0 (service scope) spans all users.
func (s *SessionStore) UnratedFactSessions(ctx context.Context) ([]string, error) {
	args := []any{}
	userWhere := ""
	if s.userID != 0 {
		args = append(args, s.userID)
		userWhere = fmt.Sprintf(" AND ci.user_id = $%d", len(args))
	}
	rows, err := s.pool.Query(ctx,
		`SELECT DISTINCT ci.session_id
		FROM context_injections ci
		WHERE ci.ref_type = 'fact' AND ci.channel = 'recall'`+
			userWhere+`
		AND EXISTS (SELECT 1 FROM session_turns st WHERE st.session_id = ci.session_id)
		AND NOT EXISTS (
			SELECT 1 FROM context_feedback cf
			WHERE cf.ref_id = ci.ref_id AND cf.ref_type = ci.ref_type
			AND cf.session_id = ci.session_id
		)
		ORDER BY ci.session_id`,
		args...,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// GetSessionTurns returns all turns for a given session, ordered by turn index.
// Scoped-read: filters AND user_id = s.userID when userID != 0.
func (s *SessionStore) GetSessionTurns(ctx context.Context, sessionID string) ([]memstore.SessionTurn, error) {
	args := []any{sessionID}
	userWhere, args := s.userClause("AND", args)
	rows, err := s.pool.Query(ctx,
		`SELECT session_id, uuid, turn_index, role, content, cwd, created_at
		FROM session_turns
		WHERE session_id = $1`+
			userWhere+`
		ORDER BY turn_index ASC`,
		args...,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var turns []memstore.SessionTurn
	for rows.Next() {
		var t memstore.SessionTurn
		if err := rows.Scan(&t.SessionID, &t.UUID, &t.TurnIndex, &t.Role, &t.Content, &t.CWD, &t.CreatedAt); err != nil {
			return nil, err
		}
		turns = append(turns, t)
	}
	return turns, rows.Err()
}

// FeedbackScore returns the average feedback score for a ref across all sessions.
// Returns 0 if no feedback exists.
// Scoped-read: filters AND user_id = s.userID when userID != 0.
func (s *SessionStore) FeedbackScore(ctx context.Context, refID, refType string) (float64, error) {
	args := []any{refID, refType}
	userWhere, args := s.userClause("AND", args)
	var score float64
	err := s.pool.QueryRow(ctx,
		`SELECT COALESCE(AVG(score), 0) FROM context_feedback
		WHERE ref_id=$1 AND ref_type=$2`+userWhere,
		args...,
	).Scan(&score)
	return score, err
}

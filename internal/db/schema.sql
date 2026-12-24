-- Users (registered accounts in --hosted mode; device-cookie/guest rows otherwise)
CREATE TABLE IF NOT EXISTS users (
    id            TEXT PRIMARY KEY,
    username      TEXT UNIQUE,        -- NULL for ephemeral guests
    display_name  TEXT NOT NULL,
    password_hash TEXT,               -- Argon2id (NULL for guests/local)
    is_guest      INTEGER NOT NULL DEFAULT 0,
    created_at    INTEGER NOT NULL
);

-- Hosted Auth & Device Pair Sessions
CREATE TABLE IF NOT EXISTS sessions (
    token_hash    TEXT PRIMARY KEY,   -- SHA-256 of HttpOnly session/device cookie
    user_id       TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    expires_at    INTEGER NOT NULL,
    created_at    INTEGER NOT NULL,
    room_scope    TEXT NOT NULL DEFAULT ''  -- non-empty: pair-claimed device, valid only for /api/r/{room_scope}/*
);

-- Study Rooms (live presence & timers stay in-memory in room.Hub)
CREATE TABLE IF NOT EXISTS rooms (
    id               TEXT PRIMARY KEY, -- e.g. "algos-4f2a" or "default"
    owner_id         TEXT REFERENCES users(id) ON DELETE SET NULL,
    title            TEXT NOT NULL,
    brain_mode       TEXT NOT NULL,    -- 'agent' | 'api' | 'hybrid'
    target_policy    TEXT NOT NULL DEFAULT 'shared_then_rotate',
    allow_guests     INTEGER NOT NULL DEFAULT 1,
    allow_guest_uploads INTEGER NOT NULL DEFAULT 0,
    owner_only_downloads INTEGER NOT NULL DEFAULT 0, -- 1: only the owner may download source files (agent bearer unaffected)
    agent_token_hash TEXT,
    llm_config_json  TEXT,
    state            TEXT NOT NULL,    -- 'WAITING_FOR_Q'|'ACTIVE'|'PAUSED'|'GRADING'|'REVEALED'
    current_q_id     INTEGER,
    timer_remaining  INTEGER,          -- persisted on PAUSED/shutdown
    created_at       INTEGER NOT NULL,
    setup_pending    INTEGER NOT NULL DEFAULT 0, -- 1 until the host presses START (nothing generated/served)
    question_types   TEXT NOT NULL DEFAULT '',   -- comma-separated allow-list; '' = all five types
    difficulty       TEXT NOT NULL DEFAULT 'adaptive', -- 'easy'|'medium'|'hard'|'adaptive'
    timer_sec        INTEGER NOT NULL DEFAULT 0, -- per-question seconds (30/60/90/120); 0 = AI decides
    interview        INTEGER NOT NULL DEFAULT 0  -- 1: practice for a spoken interview, so no question may need paper
);

-- Durable Room Membership (volatile idle/vote/heartbeat lives in memory)
CREATE TABLE IF NOT EXISTS room_members (
    room_id       TEXT NOT NULL REFERENCES rooms(id) ON DELETE CASCADE,
    user_id       TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    role          TEXT NOT NULL DEFAULT 'player', -- 'host' | 'player' | 'guest'
    joined_at     INTEGER NOT NULL,
    PRIMARY KEY (room_id, user_id)
);

-- Uploaded Sources & FTS5 Chunks
CREATE TABLE IF NOT EXISTS sources (
    id            TEXT PRIMARY KEY,
    room_id       TEXT NOT NULL REFERENCES rooms(id) ON DELETE CASCADE,
    filename      TEXT NOT NULL,
    tag           TEXT NOT NULL DEFAULT 'notes', -- 'notes' | 'practice_exam' | 'reference'
    sha256        TEXT NOT NULL,
    byte_size     INTEGER NOT NULL,
    storage_path  TEXT NOT NULL,
    enabled       INTEGER NOT NULL DEFAULT 1,
    approved      INTEGER NOT NULL DEFAULT 1,    -- 0 until host approves non-host upload in agent mode
    uploaded_by   TEXT REFERENCES users(id) ON DELETE SET NULL,
    created_at    INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS source_chunks (
    id            INTEGER PRIMARY KEY AUTOINCREMENT,
    source_id     TEXT NOT NULL REFERENCES sources(id) ON DELETE CASCADE,
    room_id       TEXT NOT NULL REFERENCES rooms(id) ON DELETE CASCADE,
    skill_key     TEXT,
    page_ref      TEXT,
    heading       TEXT,
    content       TEXT NOT NULL
);

-- The other topics a chunk teaches; its main one is source_chunks.skill_key.
CREATE TABLE IF NOT EXISTS chunk_skills (
    chunk_id  INTEGER NOT NULL REFERENCES source_chunks(id) ON DELETE CASCADE,
    skill_key TEXT NOT NULL,
    PRIMARY KEY (chunk_id, skill_key)
) WITHOUT ROWID;

CREATE VIEW IF NOT EXISTS chunk_topics AS
    SELECT id AS chunk_id, skill_key FROM source_chunks WHERE COALESCE(skill_key, '') <> ''
    UNION SELECT chunk_id, skill_key FROM chunk_skills;

CREATE VIRTUAL TABLE IF NOT EXISTS source_chunks_fts USING fts5(
    room_id UNINDEXED,
    heading,
    content,
    content='source_chunks',
    content_rowid='id'
);

-- Vision conversions cached by SHA-256 + page index (scope '': an uploaded image, hashed by the
-- server). PDF pages are keyed by the SHA-256 of the page image itself (page 0) and scoped to
-- the room, because those images come from the browser.
CREATE TABLE IF NOT EXISTS vision_cache (
    sha256        TEXT NOT NULL,
    scope         TEXT NOT NULL DEFAULT '',
    page          INTEGER NOT NULL,
    markdown      TEXT NOT NULL,
    created_at    INTEGER NOT NULL,
    source_id     TEXT NOT NULL DEFAULT '',   -- owning source for room-scoped rows (deleted with it)
    PRIMARY KEY (sha256, scope, page)
);

-- Mandatory FTS5 Sync Triggers
CREATE TRIGGER IF NOT EXISTS source_chunks_ai AFTER INSERT ON source_chunks BEGIN
    INSERT INTO source_chunks_fts(rowid, room_id, heading, content)
    VALUES (new.id, new.room_id, new.heading, new.content);
END;

CREATE TRIGGER IF NOT EXISTS source_chunks_ad AFTER DELETE ON source_chunks BEGIN
    INSERT INTO source_chunks_fts(source_chunks_fts, rowid, room_id, heading, content)
    VALUES ('delete', old.id, old.room_id, old.heading, old.content);
END;

CREATE TRIGGER IF NOT EXISTS source_chunks_au AFTER UPDATE ON source_chunks BEGIN
    INSERT INTO source_chunks_fts(source_chunks_fts, rowid, room_id, heading, content)
    VALUES ('delete', old.id, old.room_id, old.heading, old.content);
    INSERT INTO source_chunks_fts(rowid, room_id, heading, content)
    VALUES (new.id, new.room_id, new.heading, new.content);
END;

-- Room Skill Catalog (merge-only on new uploads)
CREATE TABLE IF NOT EXISTS room_skills (
    room_id       TEXT NOT NULL REFERENCES rooms(id) ON DELETE CASCADE,
    skill_key     TEXT NOT NULL,
    display_name  TEXT NOT NULL,
    created_at    INTEGER NOT NULL,
    stage         INTEGER NOT NULL DEFAULT 0, -- 1 foundation, 2 core, 3 advanced, 0 not rated yet
    on_exam       INTEGER, -- 1 a practice exam tests it, 0 none does, NULL not compared yet
    PRIMARY KEY (room_id, skill_key)
);

-- Per-User Mastery & Difficulty
CREATE TABLE IF NOT EXISTS user_skill_mastery (
    user_id        TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    room_id        TEXT NOT NULL REFERENCES rooms(id) ON DELETE CASCADE,
    skill_key      TEXT NOT NULL,
    mastery        REAL NOT NULL DEFAULT 0.30,
    difficulty     INTEGER NOT NULL DEFAULT 2,
    consec_high    INTEGER NOT NULL DEFAULT 0,
    consec_low     INTEGER NOT NULL DEFAULT 0,
    attempts       INTEGER NOT NULL DEFAULT 0,
    last_miss_note TEXT,
    updated_at     INTEGER NOT NULL,
    PRIMARY KEY (user_id, room_id, skill_key)
);

-- Question Queue & History
CREATE TABLE IF NOT EXISTS questions (
    id                 INTEGER PRIMARY KEY AUTOINCREMENT,
    room_id            TEXT NOT NULL REFERENCES rooms(id) ON DELETE CASCADE,
    seq_num            INTEGER,
    status             TEXT NOT NULL, -- 'buffered'|'active'|'revealed'|'flushed'
    skill_key          TEXT,
    difficulty         INTEGER,
    q_type             TEXT NOT NULL, -- 'single'|'multiple'|'numeric'|'short_answer'|'ordering'
    title              TEXT NOT NULL,
    payload_json       TEXT NOT NULL, -- validated, shuffled canonical JSON (stripped before reveal)
    dedup_signature    TEXT NOT NULL, -- stopword-stripped tokens / numeric skeleton
    is_spaced_replay   INTEGER NOT NULL DEFAULT 0,
    source_question_id INTEGER REFERENCES questions(id) ON DELETE SET NULL,
    created_at         INTEGER NOT NULL
);

-- Passages that made it into a question's generation prompt (agent-pushed questions have none).
-- heading/page_ref are a snapshot taken at generation time, so re-converting a source (which
-- replaces its chunks; chunk_id goes NULL) keeps the label. Deleting the source or the question
-- drops the row.
CREATE TABLE IF NOT EXISTS question_sources (
    question_id   INTEGER NOT NULL REFERENCES questions(id) ON DELETE CASCADE,
    source_id     TEXT NOT NULL REFERENCES sources(id) ON DELETE CASCADE,
    chunk_id      INTEGER REFERENCES source_chunks(id) ON DELETE SET NULL,
    heading       TEXT NOT NULL DEFAULT '',
    page_ref      TEXT NOT NULL DEFAULT '',
    UNIQUE (question_id, chunk_id)
);
CREATE INDEX IF NOT EXISTS idx_question_sources_question ON question_sources(question_id);
CREATE INDEX IF NOT EXISTS idx_question_sources_source ON question_sources(source_id);
CREATE INDEX IF NOT EXISTS idx_question_sources_chunk ON question_sources(chunk_id);

-- Spaced-Repetition Review Schedule (Leitner boxes over missed questions)
CREATE TABLE IF NOT EXISTS review_schedule (
    room_id       TEXT NOT NULL REFERENCES rooms(id) ON DELETE CASCADE,
    question_id   INTEGER NOT NULL REFERENCES questions(id) ON DELETE CASCADE,
    box           INTEGER NOT NULL DEFAULT 1, -- intervals: box 1=+4, box 2=+12, box 3=+30 Qs
    due_after_seq INTEGER NOT NULL,
    PRIMARY KEY (room_id, question_id)
);

-- Audited Regrade History
CREATE TABLE IF NOT EXISTS question_revisions (
    id                    INTEGER PRIMARY KEY AUTOINCREMENT,
    question_id           INTEGER NOT NULL REFERENCES questions(id) ON DELETE CASCADE,
    original_payload_json TEXT NOT NULL,
    patched_payload_json  TEXT NOT NULL,
    reason                TEXT NOT NULL,
    approved_by           TEXT NOT NULL, -- 'agent' | 'verifier' | user_id
    created_at            INTEGER NOT NULL
);

-- Player Answers & Scores
CREATE TABLE IF NOT EXISTS submissions (
    question_id   INTEGER NOT NULL REFERENCES questions(id) ON DELETE CASCADE,
    user_id       TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    answer_json   TEXT NOT NULL,
    is_locked_in  INTEGER NOT NULL DEFAULT 0,
    score         REAL,
    feedback      TEXT,
    submitted_at  INTEGER NOT NULL,
    PRIMARY KEY (question_id, user_id)
);

-- Shared Per-Question "Ask Why / Dispute" Thread
CREATE TABLE IF NOT EXISTS clarify_messages (
    id            INTEGER PRIMARY KEY AUTOINCREMENT,
    question_id   INTEGER NOT NULL REFERENCES questions(id) ON DELETE CASCADE,
    user_id       TEXT REFERENCES users(id) ON DELETE SET NULL,
    sender_type   TEXT NOT NULL, -- 'user' | 'ai' | 'system'
    sender_name   TEXT NOT NULL,
    is_dispute    INTEGER NOT NULL DEFAULT 0,
    content       TEXT NOT NULL,
    created_at    INTEGER NOT NULL
);

-- Free-Text Room Steering Directives
CREATE TABLE IF NOT EXISTS directives (
    id            INTEGER PRIMARY KEY AUTOINCREMENT,
    room_id       TEXT NOT NULL REFERENCES rooms(id) ON DELETE CASCADE,
    user_id       TEXT REFERENCES users(id) ON DELETE SET NULL,
    author_name   TEXT NOT NULL,
    text          TEXT NOT NULL,
    remaining     INTEGER,       -- NULL = pinned until cleared
    active        INTEGER NOT NULL DEFAULT 1,
    created_at    INTEGER NOT NULL
);

-- Internal Server Settings & Secrets
CREATE TABLE IF NOT EXISTS settings (
    key   TEXT PRIMARY KEY,
    value TEXT NOT NULL
);

-- Per-learner misconception notes: one-line diagnoses of how a learner got a question wrong,
-- fed back into question writing. 'dismissed' notes are never re-added (norm_text match).
CREATE TABLE IF NOT EXISTS misconception_notes (
    id                 INTEGER PRIMARY KEY AUTOINCREMENT,
    user_id            TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    room_id            TEXT NOT NULL REFERENCES rooms(id) ON DELETE CASCADE,
    skill_key          TEXT NOT NULL,
    text               TEXT NOT NULL,
    norm_text          TEXT NOT NULL,
    source_question_id INTEGER REFERENCES questions(id) ON DELETE SET NULL,
    status             TEXT NOT NULL DEFAULT 'active', -- 'active'|'resolved'|'dismissed'
    correct_since      INTEGER NOT NULL DEFAULT 0,     -- correct answers on the skill since creation
    created_at         INTEGER NOT NULL,
    updated_at         INTEGER NOT NULL,
    resolved_at        INTEGER
);

-- One diagnosis attempt per (question, learner): claimed before the LLM call so a late grade
-- or restart never diagnoses the same wrong answer twice.
CREATE TABLE IF NOT EXISTS diagnosis_log (
    question_id   INTEGER NOT NULL REFERENCES questions(id) ON DELETE CASCADE,
    user_id       TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    calls         INTEGER NOT NULL DEFAULT 1,  -- LLM diagnosis calls spent (capped per question)
    rediagnosed   INTEGER NOT NULL DEFAULT 0,  -- 1 once a late Ask Why re-ran the diagnosis
    created_at    INTEGER NOT NULL,
    PRIMARY KEY (question_id, user_id)
);

-- Hot-path query indexes
CREATE INDEX IF NOT EXISTS idx_sessions_user ON sessions(user_id);
CREATE INDEX IF NOT EXISTS idx_questions_room_status ON questions(room_id, status, id);
CREATE INDEX IF NOT EXISTS idx_questions_room_seq ON questions(room_id, seq_num);
CREATE INDEX IF NOT EXISTS idx_clarify_q_id ON clarify_messages(question_id, id);
CREATE INDEX IF NOT EXISTS idx_directives_room_active ON directives(room_id, active);
CREATE INDEX IF NOT EXISTS idx_misconceptions_user ON misconception_notes(room_id, user_id, skill_key, status);

-- AI usage log: one row per HTTP response from the LLM/vision endpoint (retries included).
-- Counts only: no prompt text, IPs or user agents. room_id/user_id go NULL when the room/user is
-- deleted so totals survive; room_title is a snapshot taken at insert so deleted rooms stay named.
CREATE TABLE IF NOT EXISTS llm_usage (
    id                INTEGER PRIMARY KEY AUTOINCREMENT,
    created_at        INTEGER NOT NULL,
    room_id           TEXT REFERENCES rooms(id) ON DELETE SET NULL,
    room_title        TEXT NOT NULL DEFAULT '',
    user_id           TEXT REFERENCES users(id) ON DELETE SET NULL,
    purpose           TEXT NOT NULL,   -- generate|verify|diagnose|clarify|grade|index_source|vision|bench|other
    model             TEXT NOT NULL DEFAULT '',
    prompt_tokens     INTEGER NOT NULL DEFAULT 0,
    completion_tokens INTEGER NOT NULL DEFAULT 0,
    ok                INTEGER NOT NULL DEFAULT 1  -- 0: HTTP error or unusable reply
);
CREATE INDEX IF NOT EXISTS idx_llm_usage_room ON llm_usage(room_id);
CREATE INDEX IF NOT EXISTS idx_llm_usage_user ON llm_usage(user_id);
CREATE INDEX IF NOT EXISTS idx_llm_usage_created ON llm_usage(created_at);

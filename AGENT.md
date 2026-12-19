# LockIn Contributor & Coding-Agent Guide

If you are modifying or operating inside this repository:

- **Architecture & Spec:** State machine, SQLite schema, API contracts, security invariants, and visual rules live in [DESIGN.md](./DESIGN.md).
- **Package Layout:**
  - `cmd/lockin` — Single-binary CLI (`serve`, `eject-ui`, `state`, `wait`, `push`, `reply`, `grade`, `regrade`, `mcp`, `bench`, `export`, `import`, `version`) and `LOCKIN_*` env/flag wiring.
  - `internal/db` — Pure-Go SQLite (`modernc.org/sqlite`, WAL + `foreign_keys = ON`), FTS5 source chunks, rooms, questions, submissions, mastery, and revisions.
  - `internal/auth` — Scoped room bearer tokens, Argon2id user passwords, and HMAC-signed session cookies.
  - `internal/question` — Validation, canonicalization, `answer.expr` math evaluator, option shuffling, structural dedup, grading (`single`, `multiple`, `numeric`, `short_answer`, `ordering`), and `PublicQuestionDTO` stripping.
  - `internal/mastery` — Per-skill EMA mastery updates, SM-2-style spaced repetition, and targeting policies (`shared_then_rotate`, `weakest_active`, `rotating_focus`, `group_average`).
  - `internal/profile` — Per-learner weakness profile (targeting reason, error log, active misconception notes; learner text wrapped untrusted) shared by the built-in prompt, `/wait` and the MCP `lockin_profile` tool.
  - `internal/room` — In-memory `Hub` state machine, adaptive timers, idle/disconnect handling, vote-to-next, clarify locks, and multi-room `Manager`.
  - `internal/llm` — Fair per-room round-robin OpenAI-compatible client, JSON/LaTeX repair, background Mastery Engine (`api`/`hybrid`), blind verifier, and `RunBench`.
  - `internal/library` — Path-traversal-safe upload store, text/code/`docx`/`pptx` extraction with zip-bomb caps, `pdf.js` page parsing, and chunking.
  - `internal/export` — `misses-md`, two-column `misses-tex`, and `.lockin.json` replay pack serialization/parsing.
  - `internal/agent` — `/agent.md` spec, `<untrusted_room_data>` prompt framing, and stdio JSON-RPC 2.0 MCP server (`ServeMCP`).
  - `internal/server` — HTTP/SSE router, strict CSP/security headers, gzip/ETag static caching, and hosted/local API handlers.
- **Pure-Go Static Build:** `CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o lockin ./cmd/lockin` (keep `go.mod` at `go 1.26.0`).
- **Frontend (`ui/`):**
  - Strictly preserve the **Braun / Dieter Rams** design language and **Forbidden List** (`DESIGN.md` §12: zero pill badges, zero nested cards, zero shadows/gradients, zero emojis, zero inline `<script>` or `on*=` attributes, SVGs only via `<img src="data:image/svg+xml;base64,...">`).
  - After editing `ui/index.html`, `ui/tokens.css`, `ui/style.css`, or `ui/app.js`, run `npm run build:ui` before committing or compiling.
- **Verification:** Always run `go vet ./...` and `go test -count=1 ./...` before reporting completion.

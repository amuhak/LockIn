# LockIn

> Single-binary, open-source adaptive multiplayer study server with synchronized timers, lock-ins, smart idle detection, spaced-repetition replay, live "Ask Why" threads, Room Document Library, and dual **Coding-Agent Bridge** + **Built-in LLM / Hybrid Engine**.

Built to [DESIGN.md](./DESIGN.md) using the **Braun / Dieter Rams Industrial Functionalism** control-surface UI (default **2 AM Anodized** `#141413`, plus `#000000` OLED and `#EAE8E1` Matte Putty polarities).

---

## 1. Quick Start (Single Binary)

Zero CGo and zero Node.js required at runtime—SQLite (`modernc.org/sqlite`), KaTeX, Mermaid, and `pdf.js` are embedded directly into the binary.

```bash
# Build static binary
CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o lockin ./cmd/lockin

# Start a local single-room study session on :8080
./lockin serve --port 8080 --data-dir ./data --title "CS3251 Final Cram"
```

Open `http://localhost:8080` (share over LAN, Tailscale Serve/Funnel, or `cloudflared`). In local mode, `lockin serve` prints a **Copy-Paste Coding-Agent Prompt** containing your room URL and scoped bearer token once, on first start (or when `LOCKIN_ROOM_TOKEN` is set). Only a hash is stored; later, **COPY AGENT PROMPT** in the UI issues a new token and invalidates the old one.

Verify health anytime at `GET /healthz`.

---

## 2. Docker Compose Hosted Deployment (Multi-Room)

Deploy LockIn in `--hosted` multi-user mode with persistent SQLite + uploads storage under `/data`:

```bash
cp .env.example .env
# Edit .env as needed (LOCKIN_INVITE_CODE, LOCKIN_LLM_URL, etc.)
docker compose up -d --build
```

- **Persistent Volume:** `lockin_data:/data` stores `/data/lockin.db` and `/data/uploads` (`LOCKIN_DATA_DIR=/data`).
- **Behind a tunnel / reverse proxy:** the port is published on `127.0.0.1` by default (`LOCKIN_PUBLISH_ADDR`). Point Cloudflare Tunnel, nginx, etc. at `http://localhost:${LOCKIN_PORT}`. `LOCKIN_TRUSTED_PROXIES` (default: private ranges) lets per-IP rate limits read the real client IP from `X-Forwarded-For`, since container traffic arrives from the Docker gateway rather than loopback.
- **Healthcheck:** Built-in container `HEALTHCHECK` polls `http://127.0.0.1:8080/healthz`.
- **Host-side LLM Access:** `docker-compose.yml` maps `host.docker.internal:host-gateway`, so you can set `LOCKIN_LLM_URL=http://host.docker.internal:11434/v1` in `.env` to reach Ollama/llama.cpp/vLLM running on the host.
- **Configuration Precedence:** Explicit CLI flags override `LOCKIN_*` environment variables, which override built-in defaults. Setting `--data-dir` / `LOCKIN_DATA_DIR` derives `<data-dir>/lockin.db` and `<data-dir>/uploads` unless `--db` / `LOCKIN_DB` or `--uploads-dir` / `LOCKIN_UPLOADS_DIR` is explicitly provided.

### Backups, schema migrations & restore

The schema is versioned with `PRAGMA user_version`; migrations run at startup, each in its own transaction. A database newer than the binary is refused untouched (`database is at schema version X but this binary only knows up to Y`), so rolling back the binary means restoring a backup.

| Env / flag | Default | |
| --- | --- | --- |
| `LOCKIN_BACKUP_INTERVAL` / `--backup-interval` | `24h` | Periodic `VACUUM INTO` snapshot; `0` disables periodic backups (pre-migration backups still happen). |
| `LOCKIN_BACKUP_DIR` / `--backup-dir` | `<db dir>/backups` (`/data/backups` in Docker) | Same volume as the DB, so also lost with it: copy it off-host for real disaster recovery. |
| `LOCKIN_BACKUP_KEEP` / `--backup-keep` | `7` | Newest periodic backups kept. Pre-migration backups (`lockin-<UTC>-v<from>-pre-migrate.db`, taken before any pending migration; startup aborts if one fails) keep the newest 3 separately. |

While a backup runs, other database queries wait (single connection).

**Restore:** stop the container, copy a backup over `/data/lockin.db`, delete `/data/lockin.db-wal` and `/data/lockin.db-shm`, start it.

```bash
docker compose stop lockin
docker compose run --rm --no-deps --entrypoint sh lockin -c \
  'cp /data/backups/lockin-<stamp>-periodic.db /data/lockin.db && rm -f /data/lockin.db-wal /data/lockin.db-shm'
docker compose start lockin
```

### Usage stats & admins

Every call to the LLM or vision model is logged (`llm_usage`: time, room, triggering user, purpose, model, prompt/completion tokens; no prompt text, IPs or user agents). Servers that omit `usage` in replies log 0 tokens. Questions answered/correct come from scored submissions (correct = score ≥ 1.0), so they disappear with a deleted room; token totals survive it.

- Everyone sees their own numbers on the dashboard (`GET /api/me/stats`).
- `/admin` (`GET /api/admin/stats`) shows per-purpose, per-user, per-room and daily totals to admins only.

| Env / flag | Default | |
| --- | --- | --- |
| `LOCKIN_ADMINS` / `--admins` | empty | Comma-separated usernames (case-insensitive) of registered accounts allowed on `/admin`. Empty disables the page (404) in hosted mode; in local mode the loopback operator is always admin. Register the account before listing it: an unregistered name goes to whoever signs up with it first. |

---

## 3. Built-In LLM & Hybrid Mode

LockIn supports three per-room brain modes (`--brain-mode` / `LOCKIN_BRAIN_MODE`):

- **`agent`** *(default)* — External coding agent drives the room via HTTP or `lockin mcp`. Zero GPU usage on the server.
- **`api`** — Built-in Go Mastery Engine calls any OpenAI-compatible Chat Completions endpoint (`--llm-url`, `--llm-api-key`, `--llm-model`), maintaining a 2-question async prefetch buffer, fair per-room round-robin concurrency (`--llm-max-concurrency`), optional extra room for models that think before answering (`--llm-reasoning-effort`, `--llm-thinking-tokens`), automatic JSON/LaTeX repair, and deterministic `answer.expr` verification.
- **`hybrid`** — Primary fast model prefetches questions while a secondary verifier/tutor model (`--verifier-url`, `--verifier-api-key`, `--verifier-model`) handles blind answer-key verification, short-answer rubric grading, and "Ask Why" clarifications.

```bash
./lockin serve \
  --brain-mode hybrid \
  --target-policy shared_then_rotate \
  --llm-url http://127.0.0.1:11434/v1 \
  --llm-model qwen2.5:14b \
  --verifier-url https://api.openai.com/v1 \
  --verifier-api-key "$OPENAI_API_KEY" \
  --verifier-model gpt-4o-mini
```

Adaptive targeting policies (`--target-policy` / `LOCKIN_TARGET_POLICY`): `shared_then_rotate` (default: drill a skill every active player is weak at, then each player's own weak spots in turn), `weakest_active`, `rotating_focus`, or `group_average`.

**Personalized drilling:** questions are written from each learner's weaknesses, not just a skill name. The writer sees the targeted learner's last misses on the skill (their answer as option text, the correct answer, grader feedback) and one-line misconception notes diagnosed after each wrong answer (one small background LLM call per wrong answer; never on the room's hot path). Learners see only their own notes under YOUR WEAK SPOTS and can dismiss wrong ones; dismissed notes never come back, and a note resolves after 2 correct answers on its skill. Coding-agent rooms get the same profile in `need_question` and `lockin_profile`, and can write notes with `lockin_note_misconception`.

---

## 4. Coding-Agent Bridge & Stdio MCP (`lockin mcp`)

Every room publishes a live machine-readable contract at `GET /agent.md` and exposes priority-ordered long-polling (`clarify_request -> grade_request -> source_added -> directives_changed -> need_question -> noop`).

### Stdio MCP Server

Connect any MCP-compatible client (Claude Code, Codex, Cursor, Antigravity, OpenCode) over newline-delimited JSON-RPC 2.0:

```bash
lockin mcp --url http://127.0.0.1:8080/api/r/default --token "$LOCKIN_ROOM_TOKEN"
```

Exposed MCP tools: `lockin_state`, `lockin_wait`, `lockin_push`, `lockin_reply`, `lockin_grade`, `lockin_regrade`, `lockin_list_sources`, `lockin_get_source`.

### Direct CLI Helpers

```bash
export LOCKIN_ROOM_TOKEN="gr_live_..."

lockin state   --url http://127.0.0.1:8080/api/r/default
lockin wait    --url http://127.0.0.1:8080/api/r/default --timeout 55
lockin push    --url http://127.0.0.1:8080/api/r/default question.json
lockin reply   --url http://127.0.0.1:8080/api/r/default --q 12 "Here is why..."
lockin grade   --url http://127.0.0.1:8080/api/r/default --q 15 --user u_abc --score 0.85 --feedback "Clear derivation."
lockin regrade --url http://127.0.0.1:8080/api/r/default --q 12 --reason "Accept prior-SRTT convention" --by host patched.json
```

`lockin grade` also accepts batch JSON via stdin or file (`{"question_id": 15, "grades": [...]}`).

---

## 5. Room Document Library

Participants (or room hosts/owners) can upload study materials into a room's library drawer (`--uploads-dir`, `--auto-approve-uploads`):

- **One Markdown document per upload:** every source is stored as canonical Markdown (headings, lists, pipe tables, `$…$` / `$$…$$` math). Originals are deleted once converted, so the 100 MiB hosted quota counts Markdown bytes only, and agents download the Markdown.
- **Images and PDFs:** with a vision model (`--vision-url`, `--vision-model`, `--vision-api-key`; default to `--llm-*`), images are transcribed in the background and PDFs are rasterized page by page in the browser (bundled offline `pdf.js`) and transcribed `--vision-pages-per-call` (default 5) pages per request, `--vision-concurrency` at a time. The status shows `converting 35/100`; results are cached by file hash. Without a vision model images stay unread and PDFs use their text layer (browser `pdf.js`, or `--extractor "pdftotext"`).
- **Office & Text/Code:** Pure-Go conversion of `.pptx` (one section per slide), `.docx` (headings, lists, tables, emphasis; zip-bomb entry and decompressed-byte caps), `.md`, `.txt`, `.tex`, `.json`, `.csv`, and source code (fenced).
- **Guests can keep their progress:** a guest is one identity across rooms on a device, and **SAVE PROGRESS** in the room header turns it into an account in place (`POST /api/auth/register` with `keep_guest_progress: true`). It needs the referral code when `LOCKIN_INVITE_CODE` is set. Logging in to an existing account instead asks whether to add the guest's progress to it (`merge_guest: true` on `POST /api/auth/login`). There is no password reset.
- **Owner-only downloads:** the host's setup screen has an "Only I can download source files" option (`owner_only_downloads`, default off). When on, only the owner (and whoever uploaded that file) can fetch `GET /api/r/{id}/sources/{source_id}`; other members and guests get 403, the source list stays visible, and the room's agent (bearer token) and built-in AI are unaffected.
- **Indexing & Retrieval:** Approved chunks are indexed in SQLite FTS5 (`sources_fts`) for grounded question generation and Ask Why citations, and wrapped in `<untrusted_room_data>` tags for prompt-injection defense. Per question, chunks are bm25-ranked against the target skill plus the learner's misconceptions and missed stems, sampled from the top results, and rotated so the same chunks do not win every turn.

---

## 6. Exports & Replay Packs (`lockin export` / `lockin import`)

Export missed questions or full study sheets either **offline directly from SQLite** or **remotely from a running room**:

```bash
# Offline Markdown study sheet of missed questions -> stdout
lockin export --db ./data/lockin.db --room default --format misses-md

# Dense two-column printable LaTeX cheat sheet of ALL revealed questions -> file
lockin export --db ./data/lockin.db --room default --format misses-tex --all --out cheatsheet.tex

# Portable .lockin.json replay pack downloaded from a live room
lockin export --url http://127.0.0.1:8080/api/r/default --token "$LOCKIN_ROOM_TOKEN" --format pack-json --out pack.lockin.json

# Import a .lockin.json replay pack into a room
lockin import --url http://127.0.0.1:8080/api/r/default --token "$LOCKIN_ROOM_TOKEN" pack.lockin.json
```

---

## 7. LLM Reliability Benchmark (`lockin bench`)

Benchmark any OpenAI-compatible model against LockIn's JSON/LaTeX repair pipeline, schema validator, and blind choice verifier before using it in a live room:

```bash
lockin bench --llm-url http://127.0.0.1:11434/v1 --llm-model qwen2.5:14b --turns 10
lockin bench --llm-url http://127.0.0.1:11434/v1 --llm-model qwen2.5:14b --turns 20 --json
```

---

## 8. Live UI Customization (`lockin eject-ui`)

Extract the embedded UI and vendor runtime assets to `./ui` and hot-serve edits without recompiling Go:

```bash
lockin eject-ui --out ./ui
lockin serve --ui-dir ./ui
```

Files missing from `./ui` fall back to the embedded copies. `eject-ui` refuses to overwrite existing files unless given `--force`. In Docker, mount `./ui:/ui:ro` and set `LOCKIN_UI_DIR=/ui`.

---

## Development

```bash
# Rebuild minified/tree-shaken UI & vendor assets into ui/dist/
npm install
npm run build:ui

# Static checks & full Go test suite
go vet ./...
go test -v -count=1 ./...
node --check ui/dist/app.min.js
```

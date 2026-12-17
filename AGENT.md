# Grind Coding Agent Quickstart

If you are a coding agent modifying or operating inside this repository:

- Architecture, state machine, database schema, security invariants, and design language live in [DESIGN.md](./DESIGN.md).
- Pure-Go (`CGO_ENABLED=0`) static build: `go build -trimpath -ldflags="-s -w" -o grind ./cmd/grind` (uses `modernc.org/sqlite`).
- Frontend assets under `ui/`:
  - Source files (`index.html`, `tokens.css`, `style.css`, `app.js`) must strictly preserve the **Braun / Dieter Rams** design language and **Forbidden List** (`DESIGN.md` §12: zero pill badges, zero nested cards, zero shadows/gradients, zero emojis, zero inline `<script>` or `on*=` attributes, SVGs only via `<img src="data:image/svg+xml;base64,...">`).
  - Run `npm run build:ui` (or `go generate ./ui`) after editing files in `ui/` to rebuild compacted, tree-shaken assets under `ui/dist/` before committing or compiling.
- Run the full Go test suite with `go test -v -count=1 ./...`.

# Grind

> Open-source, single-binary adaptive multiplayer study server with synchronized timers, lock-ins, smart idle detection, vote-to-next, live "Ask Why" threads, and a plain HTTP **Coding-Agent Bridge**.

Built strictly to [DESIGN.md](./DESIGN.md) using the **Braun / Dieter Rams Industrial Functionalism** control-surface UI (default **2 AM Anodized** `#141413`, plus `#000000` OLED and `#EAE8E1` Matte Putty polarities).

## Quickstart (Local Room)

```bash
# Build static binary (zero CGo, zero Node required at runtime)
CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o grind ./cmd/grind

# Start a study room on :8080
./grind serve --port 8080 --db ./grind.db --title "CS3251 Final Cram"
```

Open `http://localhost:8080` (share over LAN, Tailscale Serve/Funnel, or cloudflared). Copy the printed **Coding-Agent Prompt** into Claude Code, Antigravity, OpenCode, or Codex pointing at your course notes directory.

## Features in v0.1

- **Multiplayer Synchronization:** Real-time SSE (`BroadcastChannel` shared stream across browser tabs, proxy-safe `X-Accel-Buffering: no`, 15s keepalive), adaptive countdown, silent draft failsafe, lock-in indicators, `PAUSED` offline timer freeze, smart `:zzz:` idle protection on active rounds, and vote-to-next with Clarify-in-flight protection.
- **Question Types & Guardrails:** `single`, `multiple` (`partial_half` & `exact`), and `numeric` (deterministic Go `answer.expr` math verification, fractions, units, `accepted_values`). Strict `PublicQuestionDTO` answer stripping, cross-reference shuffle guard, markdown bold anti-leak check, offline bundled KaTeX (`trust: false`), SVG-via-`<img src="data:image/svg+xml;base64,...">`, and smart structural dedup.
- **Compact Web Delivery:** `scripts/build-ui.mjs` (`esbuild`) compacts JS/CSS/HTML (`~83.6%` smaller over gzip), pre-compressed & cached with `ETag` / `304` and immutable vendor caching.
- **Live Hacking (`eject-ui`):** Run `grind eject-ui --out ./ui` and `grind serve --ui-dir ./ui` to modify frontend HTML/CSS/JS live without recompiling Go.
- **Coding-Agent CLI Helpers:** `grind state`, `grind wait`, `grind push`, and `grind reply`.

## Development

```bash
# Rebuild minified/treeshaken UI assets into ui/dist/
npm install
npm run build:ui

# Run full test suite & static checks
go vet ./...
go test -v -count=1 ./...
node --check ui/dist/app.min.js
```

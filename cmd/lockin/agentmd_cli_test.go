package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/amuhak/lockin/internal/agent"
)

// splitShellLine tokenizes a documented one-line shell command (double quotes,
// backslash escapes, "$ROOM_TOKEN" expansion, and a trailing "< file" redirect).
func splitShellLine(t *testing.T, line string) (args []string, stdinFile string) {
	t.Helper()
	var toks []string
	var cur strings.Builder
	inTok, inQuote := false, false
	for i := 0; i < len(line); i++ {
		c := line[i]
		switch {
		case inQuote && c == '\\' && i+1 < len(line):
			i++
			cur.WriteByte(line[i])
		case c == '"':
			inQuote = !inQuote
			inTok = true
		case !inQuote && c == ' ':
			if inTok {
				toks = append(toks, cur.String())
				cur.Reset()
				inTok = false
			}
		default:
			cur.WriteByte(c)
			inTok = true
		}
	}
	if inTok {
		toks = append(toks, cur.String())
	}
	for i := 0; i < len(toks); i++ {
		if toks[i] == "<" && i+1 < len(toks) {
			stdinFile = toks[i+1]
			i++
			continue
		}
		args = append(args, strings.ReplaceAll(toks[i], "$ROOM_TOKEN", "tok"))
	}
	return args, stdinFile
}

// TestAgentMDCLIExamplesRun executes every `lockin ...` line documented in /agent.md
// against a stub room server, so the docs cannot drift from the real subcommands/flags.
func TestAgentMDCLIExamplesRun(t *testing.T) {
	var mu sync.Mutex
	hits := map[string]int{}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		hits[r.Method+" "+r.URL.Path]++
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer ts.Close()

	runners := map[string]func([]string) error{
		"state": runState, "wait": runWait, "push": runPush, "reply": runReply,
		"grade": runGrade, "regrade": runRegrade, "mcp": runMCP,
	}

	md := agent.RenderAgentMD(ts.URL, "cs3251")
	var lines []string
	for _, l := range strings.Split(md, "\n") {
		if strings.HasPrefix(l, "lockin ") {
			lines = append(lines, l)
		}
	}
	if len(lines) < len(runners) {
		t.Fatalf("expected a documented example for each of %d agent subcommands, found %d", len(runners), len(lines))
	}

	stdinPath := filepath.Join(t.TempDir(), "in.json")
	if err := os.WriteFile(stdinPath, []byte(`{"title":"x"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	origStdin := os.Stdin
	defer func() { os.Stdin = origStdin }()

	documented := map[string]bool{}
	for _, line := range lines {
		args, redirect := splitShellLine(t, line)
		sub := args[1]
		run, ok := runners[sub]
		if !ok {
			t.Errorf("agent.md documents unknown subcommand %q: %s", sub, line)
			continue
		}
		documented[sub] = true
		f, err := os.Open(stdinPath)
		if err != nil {
			t.Fatal(err)
		}
		os.Stdin = f
		if err := run(args[2:]); err != nil {
			t.Errorf("documented command failed (redirect=%q): %s\n  error: %v", redirect, line, err)
		}
		_ = f.Close()
	}
	for sub := range runners {
		if !documented[sub] {
			t.Errorf("agent.md has no CLI example for `lockin %s`", sub)
		}
	}
	for _, want := range []string{"GET /api/r/cs3251/state", "GET /api/r/cs3251/wait", "POST /api/r/cs3251/push", "POST /api/r/cs3251/reply", "POST /api/r/cs3251/grade", "POST /api/r/cs3251/regrade"} {
		if hits[want] == 0 {
			t.Errorf("documented CLI examples never called %s (hits=%v)", want, hits)
		}
	}
}

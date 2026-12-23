// Package cmd holds one function per whisper subcommand. Each returns a process
// exit code. Shared filesystem/state logic lives in internal/store.
package cmd

import (
	"fmt"
	"github.com/druide67/claude-whisper/internal/store"
	"os"
	"path/filepath"
	"strings"

	"github.com/druide67/claude-whisper/internal/multi"
	"github.com/druide67/claude-whisper/internal/peerid"
)

// readSelfPeer returns the peer-id from ./.whisper-peer, or "" if absent/invalid.
func readSelfPeer() string { return readPeerIn(".") }

// hookProject is the project a hook runs for: where Claude Code was started,
// not where its shell went since (a hook's cwd follows every `cd`).
func hookProject() string {
	if d := os.Getenv("CLAUDE_PROJECT_DIR"); filepath.IsAbs(d) {
		return d
	}
	cwd, _ := os.Getwd()
	return cwd
}

func readPeerIn(dir string) string {
	b, err := os.ReadFile(filepath.Join(dir, ".whisper-peer"))
	if err != nil {
		return ""
	}
	id := strings.TrimSpace(string(b))
	if !peerid.Valid(id) {
		return ""
	}
	return id
}

// selfPeer says who speaks when no --from is given: the session's peer (the one
// whose registry recorded its heartbeat), not the directory's. A shell that has
// `cd`'d into another peer's project must not sign that peer's name.
func selfPeer(p store.Paths) (peer string, overrode string) {
	cwd := readSelfPeer()
	if own := sessionPeer(p); own != "" && own != cwd {
		return own, cwd
	}
	return cwd, ""
}

// sessionPeer finds the peer whose session registry knows this session
// (most recent heartbeat wins), or "" outside a session or when none does.
func sessionPeer(p store.Paths) string {
	sid := strings.TrimSpace(os.Getenv("CLAUDE_CODE_SESSION_ID"))
	if !peerid.ValidSession(sid) {
		return ""
	}
	files, _ := filepath.Glob(filepath.Join(filepath.Dir(p.MultiState("x")), "*.json"))
	best, seen := "", int64(-1)
	for _, f := range files {
		peer := strings.TrimSuffix(filepath.Base(f), ".json")
		if !peerid.Valid(peer) {
			continue
		}
		if e := multi.Load(f).Sessions[sid]; e != nil && e.LastSeen > seen {
			best, seen = peer, e.LastSeen
		}
	}
	return best
}

// outsider reports a session no registry knows: it may sign with the
// directory's peer, but it will never read that peer's mail.
func outsider(p store.Paths) bool {
	return peerid.ValidSession(strings.TrimSpace(os.Getenv("CLAUDE_CODE_SESSION_ID"))) && sessionPeer(p) == ""
}

// evictElsewhere removes sid from every registry but peer's. An entry left in
// another peer's registry can hold that peer's mailbox while never reading it.
// One lock at a time, and never with peer's own lock held.
func evictElsewhere(p store.Paths, peer, sid string) {
	files, _ := filepath.Glob(filepath.Join(filepath.Dir(p.MultiState("x")), "*.json"))
	for _, f := range files {
		if f == p.MultiState(peer) || multi.Load(f).Sessions[sid] == nil {
			continue
		}
		release, err := store.Lock(f)
		if err != nil {
			continue // the next prompt tries again
		}
		ms := multi.Load(f)
		ms.Evict(sid)
		_ = multi.Save(f, ms)
		release()
	}
}

// truncRunes returns s truncated to at most n runes. UTF-8 safe: a byte-slice
// s[:n] could cut a multibyte character in half and emit invalid UTF-8 into
// the hook output or a sentinel.
func truncRunes(s string, n int) string {
	if len(s) <= n { // bytes ≤ n ⇒ runes ≤ n
		return s
	}
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n])
}

// inFlight reports whether a message basename is currently being delivered —
// claimed by a session (run/claims/<sid>/) or staged by the extension leader
// (run/processing/).
func inFlight(p store.Paths, base string) bool {
	if fileExists(filepath.Join(p.Root, "run", "processing", base)) {
		return true
	}
	claims := filepath.Join(p.Root, "run", "claims")
	entries, err := os.ReadDir(claims)
	if err != nil {
		return false
	}
	for _, e := range entries {
		if e.IsDir() && fileExists(filepath.Join(claims, e.Name(), base)) {
			return true
		}
	}
	return false
}

// errf prints to stderr (newline appended) and returns code, for one-line
// `return errf(1, "...")` at call sites.
func errf(code int, format string, a ...any) int {
	if !strings.HasSuffix(format, "\n") {
		format += "\n"
	}
	fmt.Fprintf(os.Stderr, format, a...)
	return code
}

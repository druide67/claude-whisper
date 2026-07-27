package cmd

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/druide67/claude-whisper/internal/store"
)

// Clean implements: whisper clean [days]. Removes archived messages older than
// `days` days (default 7). A non-numeric arg is tolerated (falls back to 7),
// matching the historical behavior.
func Clean(args []string) int {
	days := 7
	if len(args) > 0 {
		if n, err := strconv.Atoi(args[0]); err == nil && n >= 0 {
			days = n
		}
	}
	p := store.New()
	cutoff := time.Now().Add(-time.Duration(days) * 24 * time.Hour)

	entries, err := os.ReadDir(p.Archive())
	if err != nil {
		if os.IsNotExist(err) {
			// No archive is not "nothing to clean": the journals below have
			// their own retention, and a bus whose mail is delivered but never
			// archived is exactly where they grow unattended.
			if n := trimJournals(p, cutoff); n > 0 {
				fmt.Printf("🧹 whisper clean: no archive; dropped %d journal line(s) older than %d day(s).\n", n, days)
			} else {
				fmt.Println("Nothing to clean (no archive).")
			}
			return 0
		}
		return errf(1, "Error: read archive: %v", err)
	}
	removed := 0
	for _, e := range entries {
		name := e.Name()
		if !isMsg(name) {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		if info.ModTime().Before(cutoff) {
			if os.Remove(filepath.Join(p.Archive(), name)) == nil {
				removed++
			}
		}
	}
	trimmed := trimJournals(p, cutoff)
	fmt.Printf("🧹 whisper clean: removed %d archived message(s) older than %d day(s)", removed, days)
	if trimmed > 0 {
		fmt.Printf(", dropped %d journal line(s) as old", trimmed)
	}
	fmt.Println(".")
	return 0
}

// trimJournals drops journal lines older than the same cutoff as the archive.
//
// state/delivery.log and state/wake.log are append-only audit trails that carry
// SESSION TITLES — the names the user typed on their own conversations. Nothing
// purged them: they grew forever, on disk, holding personal wording long after
// the messages they describe had been cleaned away. Retention now follows the
// mail: what the archive no longer keeps, the journal about it does not either.
//
// Best-effort by design, like the journals themselves. A malformed or
// unreadable line is kept rather than guessed away, and any failure leaves the
// file untouched — an audit trail that eats itself on a bad parse is worse than
// one that grows.
func trimJournals(p store.Paths, cutoff time.Time) int {
	total := 0
	for _, name := range []string{"delivery.log", "wake.log"} {
		path := filepath.Join(p.State(), name)
		b, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		var kept []string
		dropped := 0
		for _, line := range strings.Split(strings.TrimRight(string(b), "\n"), "\n") {
			if line == "" {
				continue
			}
			var e struct {
				TS string `json:"ts"`
			}
			if json.Unmarshal([]byte(line), &e) != nil || e.TS == "" {
				kept = append(kept, line) // undatable: keep, never guess
				continue
			}
			t, err := time.Parse(time.RFC3339, e.TS)
			if err != nil {
				kept = append(kept, line)
				continue
			}
			if t.Before(cutoff) {
				dropped++
				continue
			}
			kept = append(kept, line)
		}
		if dropped == 0 {
			continue
		}
		body := ""
		if len(kept) > 0 {
			body = strings.Join(kept, "\n") + "\n"
		}
		if store.AtomicWrite(path, []byte(body)) == nil {
			total += dropped
		}
	}
	return total
}

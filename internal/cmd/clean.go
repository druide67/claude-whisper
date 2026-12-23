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

// Clean implements: whisper clean [days] [--yes]. Removes archived messages
// older than `days` days (default 7). A non-numeric arg is tolerated (falls back
// to 7), matching the historical behavior.
//
// `days` BELOW 1 IS REFUSED WITHOUT --yes, and the refusal is the whole point.
// A cutoff of 0 means "older than now", i.e. everything: on 20/08/2026 a peer
// typed `whisper clean 0` meaning to clean up, and erased 2862 archived messages
// and 1555 journal lines across EVERY peer, with no confirmation, no dry run and
// nothing to restore (that machine turned out to have no Time Machine
// destination configured at all). A numeric argument that silently means
// `rm -rf` on the whole bus history is a defect of this command, not a mistake of
// its caller.
//
// The blast radius grew quietly: `clean` used to touch only the archive, and
// trimJournals (added 27/07/2026, for a good reason — the journals carry session
// titles and nothing purged them) put the AUDIT TRAIL behind the same unbounded
// cutoff. Widening what a command destroys without bounding what it accepts is
// how a housekeeping verb becomes a demolition one.
func Clean(args []string) int {
	days := 7
	yes := false
	explicit := false
	for _, a := range args {
		switch a {
		case "--yes", "-y":
			yes = true
		case "-h", "--help":
			fmt.Println("Usage: whisper clean [days] [--yes]   (days < 1 wipes ALL history and needs --yes)")
			return 0
		default:
			// Negatives are PARSED, not filtered out here. They used to fall
			// through to the default of 7 because of an `n >= 0` guard, so
			// `clean -1` quietly ran a 7-day retention — a silent
			// reinterpretation of an absurd argument. And a negative cutoff
			// lands in the FUTURE, i.e. it would delete more than 0 does, so it
			// belongs behind the same refusal rather than behind an accident.
			if n, err := strconv.Atoi(a); err == nil {
				days, explicit = n, true
			}
		}
	}
	p := store.New()

	// Refuse BEFORE counting anything: the numbers below would require reading
	// the archive, and a refusal must not depend on a directory being readable.
	if explicit && days < 1 && !yes {
		return errf(1,
			"Refusing `whisper clean %d`: a cutoff under 1 day means EVERY archived message and\n"+
				"every audit line of EVERY peer, not just yours — this is the whole bus history.\n"+
				"There is no undo and no backup inside whisper.\n"+
				"  • routine housekeeping:      whisper clean 7\n"+
				"  • you really mean everything: whisper clean %d --yes",
			days, days)
	}
	// Consent to "everything" means everything, never more: a negative cutoff
	// would sit in the future and start deleting mail that has not aged at all.
	if days < 0 {
		days = 0
	}

	// Announcements set aside for a dormant peer and past their end date will
	// never be listed: archive them now, so they do not pile up.
	if dirs, err := os.ReadDir(filepath.Join(p.Root, "dormant")); err == nil {
		for _, d := range dirs {
			var past []string
			for _, f := range msgFiles(p.Dormant(d.Name())) {
				if m, ok := peekMsg(f); ok && m.Expired(time.Now()) {
					past = append(past, f)
				}
			}
			if ids, _ := withdraw(p, d.Name(), past); len(ids) > 0 {
				journal(p, map[string]any{"ev": "clean", "peer": d.Name(), "expired": ids})
			}
		}
	}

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

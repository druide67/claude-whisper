package cmd

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/druide67/claude-whisper/internal/msg"
	"github.com/druide67/claude-whisper/internal/multi"
	"github.com/druide67/claude-whisper/internal/peerid"
	"github.com/druide67/claude-whisper/internal/store"
	"github.com/druide67/claude-whisper/internal/warn"
)

// A peer silent for WHISPER_DORMANT_DAYS is dormant (derived, never stored): its
// announcements wait in dormant/<peer>/ and reach it as one digest at its next
// prompt. Mail addressed to it directly is untouched.

// digestLines caps the digest: older announcements are archived and counted.
const digestLines = 20

func dormantDays() int { return envInt("WHISPER_DORMANT_DAYS", 14) }

// peerFlags are the states a human sets. They live in state/peer-flags.json, not
// in peers.json, whose entries an external writer may replace as a whole.
type peerFlags struct {
	Retired bool `json:"retired,omitempty"`
	Pinned  bool `json:"pinned,omitempty"`
}

var flagsAlert sync.Once

func flagsPath(p store.Paths) string { return filepath.Join(p.State(), "peer-flags.json") }

func loadFlags(p store.Paths) (map[string]peerFlags, error) {
	out := map[string]peerFlags{}
	b, err := os.ReadFile(flagsPath(p))
	if os.IsNotExist(err) {
		return out, nil
	}
	if err == nil {
		err = json.Unmarshal(b, &out)
	}
	if out == nil { // a literal null
		out = map[string]peerFlags{}
	}
	if err != nil {
		return map[string]peerFlags{}, fmt.Errorf("read %s: %w", flagsPath(p), err)
	}
	return out, nil
}

// flagsOf merges the flag file with a `retired` set by hand in peers.json.
func flagsOf(p store.Paths, id string, e map[string]any) peerFlags {
	all, err := loadFlags(p)
	if err != nil {
		_ = warn.Write(p, "peer-flags", "unreadable", map[string]any{"error": err.Error()})
		flagsAlert.Do(func() { fmt.Fprintf(os.Stderr, "⚠️  whisper: retired and pinned peers unknown: %v\n", err) })
	} else {
		warn.Clear(p, "peer-flags", "unreadable")
	}
	f := all[id]
	if r, _ := e["retired"].(bool); r {
		f.Retired = true
	}
	return f
}

func isRetired(p store.Paths, pf *store.PeersFile, id string) bool {
	return flagsOf(p, id, pf.Peers[id]).Retired
}

// lastPrompt is the newest session heartbeat: only a prompt writes one, whereas
// last_seen is also refreshed by an editor opening the project.
func lastPrompt(p store.Paths, id string, e map[string]any) (time.Time, bool) {
	var newest int64
	for _, s := range multi.Load(p.MultiState(id)).Sessions {
		newest = max(newest, s.LastSeen)
	}
	if newest > 0 {
		return time.Unix(newest, 0), true
	}
	ls, _ := e["last_seen"].(string)
	t, err := time.Parse(time.RFC3339, ls)
	return t, err == nil
}

// dormantFor returns how many days a peer has been silent, and whether that makes
// it dormant. Unknown last prompt, remote, pinned or retired: never dormant.
func dormantFor(p store.Paths, id string, e map[string]any, now time.Time) (int, bool) {
	limit := dormantDays()
	if _, remote := e["transport"]; remote || limit == 0 || e == nil {
		return 0, false
	}
	t, ok := lastPrompt(p, id, e)
	if !ok {
		return 0, false
	}
	days := int(now.Sub(t).Hours() / 24)
	if days < limit {
		return days, false
	}
	f := flagsOf(p, id, e)
	return days, !f.Pinned && !f.Retired
}

func msgFiles(dir string) []string {
	entries, _ := os.ReadDir(dir)
	var out []string
	for _, e := range entries {
		if isMsg(e.Name()) {
			out = append(out, filepath.Join(dir, e.Name()))
		}
	}
	return out
}

// takeDigest empties dormant/<peer>/ into the archive and returns the digest to
// render plus the ids listed and expired. Only the session that takes the peer's
// unaddressed mail gets it; the caller holds the peer's state lock.
func (rc *runCtx) takeDigest() (digest string, listed, expired []string) {
	files := msgFiles(rc.p.Dormant(rc.peer))
	if len(files) == 0 || !rc.consume || rc.sid == "" {
		return "", nil, nil
	}
	if alive, known := rc.runningTargets(); known {
		if h := peerHolder(rc.ms, alive, ""); h != "" && h != rc.sid {
			return "", nil, nil
		}
	}
	now := time.Now()
	var live []*msg.Message
	for _, f := range files {
		m, ok := readMsg(rc.p, f)
		if !ok {
			continue // left in place behind its sentinel
		}
		// Retention counts from the digest, or the next clean would delete
		// the very files it points at.
		_ = os.Chtimes(f, now, now)
		if !archiveMsg(rc.p, f) {
			continue
		}
		if m.Expired(now) {
			expired = append(expired, m.ID)
			continue
		}
		live = append(live, m)
		listed = append(listed, m.ID)
	}
	if len(live) == 0 {
		return "", listed, expired
	}
	sort.SliceStable(live, func(i, j int) bool { return live[i].Timestamp < live[j].Timestamp })
	var b strings.Builder
	fmt.Fprintf(&b, "\n> 💤 **%d announcement(s) sent to every peer while this one was dormant.** None was addressed to it alone. Full text: Read %s/<id>.json",
		len(live), rc.p.Archive())
	if n := len(live) - digestLines; n > 0 {
		fmt.Fprintf(&b, "\n> - %d older one(s) not listed, in the same archive (ids in state/delivery.log)", n)
		live = live[n:]
	}
	for _, m := range live {
		mark := ""
		if m.Priority == "urgent" {
			mark = " URGENT"
		}
		if m.Thread != "" {
			mark += " [" + truncRunes(m.Thread, 40) + "]"
		}
		text := strings.Join(strings.Fields(m.Content), " ")
		if n := utf8.RuneCountInString(text); n > 140 {
			text = fmt.Sprintf("%s… (cut, %d chars in full)", truncRunes(text, 120), n)
		}
		fmt.Fprintf(&b, "\n> - %s %s%s [%s]: %s", truncRunes(m.Timestamp, 10), senderLabel(m), mark, m.ID, text)
	}
	return b.String(), listed, expired
}

var untilRe = regexp.MustCompile(`^(\d{1,4})([dh])$`)

// parseUntil reads the end date of an announcement: days or hours (3d, 12h), a day
// (valid through its end, local time), or an RFC 3339 instant.
func parseUntil(v string, now time.Time) (time.Time, error) {
	var t time.Time
	if g := untilRe.FindStringSubmatch(v); g != nil {
		n, _ := strconv.Atoi(g[1])
		if t = now.AddDate(0, 0, n); g[2] == "h" {
			t = now.Add(time.Duration(n) * time.Hour)
		}
	} else if day, err := time.ParseInLocation("2006-01-02", v, time.Local); err == nil {
		t = day.AddDate(0, 0, 1).Add(-time.Second)
	} else if at, err := time.Parse(time.RFC3339, v); err == nil {
		t = at
	} else {
		return t, fmt.Errorf("--until expects days or hours (3d, 12h), 2006-01-02 or an RFC 3339 time (got: %s)", v)
	}
	if !t.After(now) {
		return t, fmt.Errorf("--until is already past (got: %s)", v)
	}
	if t.After(now.AddDate(2, 0, 0)) {
		return t, fmt.Errorf("--until is over two years away (got: %s); leave it out for no end date", v)
	}
	return t, nil
}

// strayFlag returns a broadcast flag left among the words of a message.
func strayFlag(words []string) string {
	for _, a := range words {
		name, _, _ := strings.Cut(a, "=")
		if (name == "--until" || name == "--replace") && !strings.ContainsAny(a, " \n") {
			return a
		}
	}
	return ""
}

// supersedable lists the pending announcements of one sender and thread for a
// peer: what --replace retires. Ordinary messages never match.
func supersedable(p store.Paths, to, from, thread string) []string {
	var out []string
	for _, f := range append(msgFiles(p.Inbox(to)), msgFiles(p.Dormant(to))...) {
		if m, ok := peekMsg(f); ok && m.Broadcast && m.From == from && m.Thread == thread {
			out = append(out, f)
		}
	}
	return out
}

func setFlags(p store.Paths, id, verb string) error {
	release, err := store.Lock(flagsPath(p))
	if err != nil {
		return err
	}
	defer release()
	all, err := loadFlags(p)
	if err != nil {
		return err // never overwrite flags that cannot be read
	}
	f := all[id]
	switch verb {
	case "retire":
		f = peerFlags{Retired: true}
	case "restore":
		f.Retired = false
	case "pin":
		f.Pinned = true
	case "unpin":
		f.Pinned = false
	}
	if all[id] = f; f == (peerFlags{}) {
		delete(all, id)
	}
	if err := store.AtomicWriteJSON(flagsPath(p), all); err != nil || verb != "restore" {
		return err
	}
	return p.UpdatePeers(func(pf *store.PeersFile) {
		if e := pf.Peers[id]; e != nil {
			delete(e, "retired") // set by hand in the older layout
		}
	})
}

// withdraw archives announcements still pending for a peer and returns the ids
// this call really moved, apart from those a session had already read ('*').
func withdraw(p store.Paths, to string, files []string) (unread, read []string) {
	if len(files) == 0 {
		return nil, nil
	}
	if release, err := store.Lock(p.MultiState(to)); err == nil {
		defer release()
	}
	_ = store.EnsureDir(p.Archive())
	seen, now := multi.Load(p.MultiState(to)).Seen, time.Now()
	for _, f := range files {
		_ = os.Chtimes(f, now, now) // retention starts here
		if os.Rename(f, filepath.Join(p.Archive(), filepath.Base(f))) != nil {
			continue // the peer took it first: delivered, not withdrawn
		}
		if id := msgKey(f); len(seen[id]) > 0 {
			read = append(read, id)
		} else {
			unread = append(unread, id)
		}
	}
	return unread, read
}

// moveDormant hands the announcements set aside for a peer back to its inbox:
// a remote peer has no local prompt to give it a digest.
func moveDormant(p store.Paths, id string) {
	for _, f := range msgFiles(p.Dormant(id)) {
		if dst := filepath.Join(p.Inbox(id), filepath.Base(f)); !fileExists(dst) {
			_ = os.Rename(f, dst)
		}
	}
	_ = os.Remove(p.Dormant(id))
}

// Peer implements: whisper peer <id> [retire|restore|pin|unpin].
func Peer(args []string) int {
	const use = "Usage: whisper peer <peer-id> [retire|restore|pin|unpin]"
	if len(args) < 1 || len(args) > 2 || !peerid.Valid(args[0]) {
		return errf(1, use)
	}
	id, p := args[0], store.New()
	pf, err := p.ReadPeers()
	if err != nil {
		return errf(1, "Error: read peers.json: %v", err)
	}
	if !pf.IsRegistered(id) {
		return errf(1, "Error: peer %q is not registered.", id)
	}
	if len(args) == 2 {
		if !slices.Contains([]string{"retire", "restore", "pin", "unpin"}, args[1]) {
			return errf(1, use)
		}
		if err := setFlags(p, id, args[1]); err != nil {
			return errf(1, "Error: %v", err)
		}
		if pf, err = p.ReadPeers(); err != nil {
			return errf(1, "Error: read peers.json: %v", err)
		}
	}
	state := peerState(p, id, pf.Peers[id], time.Now())
	if state == "" {
		state = "active"
	}
	fmt.Printf("%s: %s, %d pending\n", id, state, pendingCount(p, id))
	return 0
}

// peerState describes what is not plainly active about a peer, "" otherwise.
func peerState(p store.Paths, id string, e map[string]any, now time.Time) string {
	var parts []string
	f := flagsOf(p, id, e)
	if f.Retired {
		parts = append(parts, "retired")
	}
	if f.Pinned {
		parts = append(parts, "pinned")
	}
	if days, ok := dormantFor(p, id, e, now); ok {
		parts = append(parts, fmt.Sprintf("dormant for %dd", days))
	}
	if n := len(msgFiles(p.Dormant(id))); n > 0 {
		parts = append(parts, fmt.Sprintf("%d announcement(s) set aside", n))
	}
	return strings.Join(parts, ", ")
}

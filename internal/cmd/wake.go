package cmd

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/druide67/claude-whisper/internal/store"
	"github.com/druide67/claude-whisper/internal/warn"
)

// Wake implements: whisper wake [on|off|status] — the operator switch of
// autonomous delivery.
//
// Autonomous wake (the `Stop` hook, see WakeWait) is the only whisper mechanism
// that makes the model act with nobody at the keyboard, so it needs an off
// switch that still works when everything else is broken. Hence a plain marker
// file, tested by every watcher before it touches any other state, and a
// documented shell equivalent printed by the command itself: an operator
// staring at a runaway wake loop must not have to trust the binary that
// produced it.
func Wake(args []string) int {
	const usage = "Usage: whisper wake [on|off|status]"
	sub := "status"
	if len(args) > 0 {
		sub = args[0]
	}
	p := store.New()
	switch sub {
	case "on":
		return wakeOn(p)
	case "off":
		return wakeOff(p)
	case "status":
		return wakeStatus(p)
	case "-h", "--help":
		fmt.Println(usage)
		return 0
	default:
		return errf(1, "whisper wake: unknown argument %q\n%s", sub, usage)
	}
}

func wakeOn(p store.Paths) int {
	off := wakeOffPath(p)
	if !fileExists(off) {
		fmt.Println("Autonomous wake is already armed.")
		return 0
	}
	if err := os.Remove(off); err != nil {
		return errf(1, "Error: remove %s: %v", off, err)
	}
	fmt.Println("✅ Autonomous wake armed.")
	fmt.Println("   Each conversation arms its watcher at the end of its next turn (Stop hook).")
	return 0
}

// wakeOff disarms in two moves, in this order on purpose: the marker first (so a
// watcher that survives the signal — or one arming right now — stops by itself),
// the signal second (so the watchers already blocked in their wait die now
// instead of at their next tick).
func wakeOff(p store.Paths) int {
	off := wakeOffPath(p)
	body := fmt.Sprintf("disarmed at %s by whisper wake off\n", time.Now().UTC().Format("2006-01-02T15:04:05Z"))
	if err := store.AtomicWrite(off, []byte(body)); err != nil {
		return errf(1, "Error: write %s: %v", off, err)
	}
	killed, stale := 0, 0
	for _, r := range wakeRecords(p) {
		if watcherAlive(p, r) {
			// Safe to signal: the record was written by the process holding the
			// per-session flock, and that lock is STILL held (flock dies with its
			// holder), so this pid cannot be a recycled stranger.
			if syscall.Kill(r.PID, syscall.SIGTERM) == nil {
				killed++
			}
		} else {
			stale++
		}
		_ = os.Remove(r.path)
	}
	fmt.Println("🛑 Autonomous wake DISARMED.")
	fmt.Printf("   Marker: %s\n", off)
	if killed > 0 {
		fmt.Printf("   Watchers signalled: %d\n", killed)
	}
	if stale > 0 {
		fmt.Printf("   Stale records cleaned: %d (watcher already gone)\n", stale)
	}
	// The wake sentinels describe a mechanism that is expected to run. Turning it
	// off resolves them — leaving them would nag forever about a deliberate state.
	for _, key := range sentinelKeys(p, "wake-disarmed") {
		warn.Clear(p, "wake-disarmed", key)
	}
	warn.Clear(p, "wake-ineffective", "")
	fmt.Printf("   Same thing without this binary: touch %s (and rm to re-arm)\n", off)
	return 0
}

func wakeStatus(p store.Paths) int {
	off := wakeOffPath(p)
	if fileExists(off) {
		fmt.Println("Autonomous wake: DISARMED")
		if b, err := os.ReadFile(off); err == nil && len(bytes.TrimSpace(b)) > 0 {
			fmt.Printf("  %s\n", strings.TrimSpace(string(b)))
		}
		fmt.Printf("  marker: %s — remove it (or whisper wake on) to re-arm\n", off)
	} else {
		fmt.Println("Autonomous wake: ARMED")
	}

	records := wakeRecords(p)
	live, dead := 0, 0
	fmt.Println("\nWatchers:")
	for _, r := range records {
		age := "?"
		if r.Started > 0 {
			age = time.Since(time.Unix(r.Started, 0)).Round(time.Second).String()
		}
		if watcherAlive(p, r) {
			live++
			fmt.Printf("  ✅ %-20s session %s  pid %d  armed %s ago\n", r.Peer, shortSID(r.SID), r.PID, age)
		} else {
			dead++
			fmt.Printf("  ⚠️  %-20s session %s  pid %d  GONE (record left behind, armed %s ago)\n",
				r.Peer, shortSID(r.SID), r.PID, age)
		}
	}
	if len(records) == 0 {
		fmt.Println("  none armed — a watcher appears at the end of a conversation turn (Stop hook)")
		fmt.Println("  if none ever appears: whisper doctor (checks the Stop hook registration)")
	}
	if dead > 0 {
		fmt.Println("  → whisper doctor --fix removes the stale records")
	}

	// Requested wake-ups, from the watchers' own journal. A count of zero over a
	// week of use is the signature of a mechanism that never fires — the failure
	// mode this journal exists for (doctor turns it into a sentinel).
	entries := wakeLogSince(p, time.Now().Add(-7*24*time.Hour))
	fmt.Printf("\nWake-ups requested (7d): %d\n", len(entries))
	if n := len(entries); n > 0 {
		last := entries[n-1]
		fmt.Printf("  last: %s  peer %s  session %s  msg %s\n", last.TS, last.Peer, shortSID(last.SID), last.MsgID)
	}
	return 0
}

// --- paths ------------------------------------------------------------------

// wakeOffPath is the kill switch. Its mere existence disarms everything, which
// is why it is an empty-ish plain file and not a key in a JSON config: `touch`
// must be enough, from any shell, with no working binary.
func wakeOffPath(p store.Paths) string { return filepath.Join(p.State(), "wake-off") }

// wakeDir holds one <sid>.lock (held by the watcher for its whole life) and one
// <sid>.json record per session — the public "who is armed" view for doctor,
// `wake status` and the menu-bar app.
func wakeDir(p store.Paths) string { return filepath.Join(p.State(), "wake") }

func wakeLogPath(p store.Paths) string { return filepath.Join(p.State(), "wake.log") }

// deliveryLogPath is written by check-inbox (journal()); read here to correlate
// a requested wake with the delivery that must have followed it.
func deliveryLogPath(p store.Paths) string { return filepath.Join(p.State(), "delivery.log") }

// --- watcher records --------------------------------------------------------

// watcherRecord is state/wake/<sid>.json: which process watches which peer's
// inbox on behalf of which session.
type watcherRecord struct {
	PID     int    `json:"pid"`
	SID     string `json:"sid"`
	Peer    string `json:"peer"`
	Started int64  `json:"started"`

	path string // the record file itself, for cleanup (never serialized)
}

func watcherRecordPath(p store.Paths, sid string) string {
	return filepath.Join(wakeDir(p), sid+".json")
}

// wakeRecords lists the watcher records on disk, sorted for stable output. A
// record proves an INTENT to watch, never that a watcher is still there —
// see watcherAlive.
func wakeRecords(p store.Paths) []watcherRecord {
	entries, err := os.ReadDir(wakeDir(p))
	if err != nil {
		return nil
	}
	var out []watcherRecord
	for _, e := range entries {
		if !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		full := filepath.Join(wakeDir(p), e.Name())
		b, err := os.ReadFile(full)
		if err != nil {
			continue
		}
		var r watcherRecord
		if json.Unmarshal(b, &r) != nil {
			continue
		}
		r.path = full
		if r.SID == "" {
			r.SID = strings.TrimSuffix(e.Name(), ".json")
		}
		out = append(out, r)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Peer != out[j].Peer {
			return out[i].Peer < out[j].Peer
		}
		return out[i].SID < out[j].SID
	})
	return out
}

// watcherAlive reports whether the watcher described by r is still running.
//
// The pid alone is not evidence: a watcher killed by `wake off` or by the hook
// timeout never runs its cleanup, so records outlive their process, and pids get
// recycled. The flock the watcher holds for its whole life settles it — flock is
// released by the kernel when the holder dies, so a lock that is still taken
// means the writer of this record is still there (and therefore that its pid is
// not a stranger's). Both must agree.
func watcherAlive(p store.Paths, r watcherRecord) bool {
	if r.PID <= 0 || !processAlive(r.PID) {
		return false
	}
	if release, free := store.TryLock(filepath.Join(wakeDir(p), r.SID)); free {
		release()
		return false
	}
	return true
}

// --- journals ---------------------------------------------------------------

// wakeEntry is one line of state/wake.log: a wake-up REQUESTED by a watcher.
// The pair (wake.log, delivery.log) is what makes a broken wake mechanism
// visible: a request with no delivery behind it means the exit-2 contract
// stopped working, which without this trail is invisible for weeks.
type wakeEntry struct {
	TS    string `json:"ts"`
	SID   string `json:"sid"`
	Peer  string `json:"peer"`
	MsgID string `json:"msg_id"`
}

// appendLog appends one JSON line to a state log. Best-effort by design: a lost
// audit line must never cost a wake-up or a delivery.
func appendLog(path string, fields map[string]any) {
	fields["ts"] = time.Now().UTC().Format("2006-01-02T15:04:05Z")
	b, err := json.Marshal(fields)
	if err != nil {
		return
	}
	if store.EnsureDir(filepath.Dir(path)) != nil {
		return
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, store.FilePerm)
	if err != nil {
		return
	}
	defer f.Close()
	_, _ = f.Write(append(b, '\n'))
}

// wakeLogSince returns the wake requests journaled since t, oldest first.
func wakeLogSince(p store.Paths, t time.Time) []wakeEntry {
	var out []wakeEntry
	for _, line := range tailLines(wakeLogPath(p), logTailBytes) {
		var e wakeEntry
		if json.Unmarshal(line, &e) != nil || e.TS == "" {
			continue
		}
		ts, err := time.Parse("2006-01-02T15:04:05Z", e.TS)
		if err != nil || ts.Before(t) {
			continue
		}
		out = append(out, e)
	}
	return out
}

// deliveryEntry is the part of a state/delivery.log line this audit needs: WHEN
// a session rendered or consumed something. Written by check-inbox.
type deliveryEntry struct {
	TS   string `json:"ts"`
	SID  string `json:"sid"`
	Peer string `json:"peer"`
	at   time.Time
}

// deliveryLogSince returns the deliveries journaled since t, oldest first.
func deliveryLogSince(p store.Paths, t time.Time) []deliveryEntry {
	var out []deliveryEntry
	for _, line := range tailLines(deliveryLogPath(p), logTailBytes) {
		var e deliveryEntry
		if json.Unmarshal(line, &e) != nil || e.TS == "" {
			continue
		}
		at, err := time.Parse("2006-01-02T15:04:05Z", e.TS)
		if err != nil || at.Before(t) {
			continue
		}
		e.at = at
		out = append(out, e)
	}
	return out
}

// deliveryFollowed reports whether a delivery landed within lag of the wake-up w
// — the definition of a wake that WORKED, since the woken turn fires
// UserPromptSubmit (measured 26/07/2026) and check-inbox journals what it did.
//
// Correlation is by session, with one deliberate slack: check-inbox journals an
// empty sid for a session whose identity it could not validate, and such a run
// still proves the wake reached the model, so a same-peer delivery counts too.
func deliveryFollowed(ds []deliveryEntry, w wakeEntry, lag time.Duration) bool {
	at, err := time.Parse("2006-01-02T15:04:05Z", w.TS)
	if err != nil {
		return false
	}
	for _, d := range ds {
		if d.at.Before(at) || d.at.After(at.Add(lag)) {
			continue
		}
		if d.SID == w.SID || (d.SID == "" && d.Peer == w.Peer) {
			return true
		}
	}
	return false
}

// logTailBytes bounds every log read. These journals are append-only and
// unbounded (a bus can run for weeks), so no reader may ever load one whole:
// 256 KiB is ~2000 entries, far more than any audit window needs.
const logTailBytes = 256 << 10

// tailLines returns the last complete lines of an append-only log, reading at
// most max bytes from the end.
func tailLines(path string, max int64) [][]byte {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil
	}
	size := fi.Size()
	n := size
	if n > max {
		n = max
	}
	buf := make([]byte, n)
	if _, err := f.ReadAt(buf, size-n); err != nil && err != io.EOF {
		return nil
	}
	lines := bytes.Split(buf, []byte("\n"))
	if size > max && len(lines) > 1 {
		lines = lines[1:] // the first one was cut mid-line by the window
	}
	var out [][]byte
	for _, l := range lines {
		if len(bytes.TrimSpace(l)) > 0 {
			out = append(out, l)
		}
	}
	return out
}

// --- helpers shared with doctor ---------------------------------------------

// sentinelKeys returns the keys of the sentinels of one kind currently on disk,
// so a resolved condition can be cleared through internal/warn (the single
// writer/clearer) instead of by globbing and unlinking behind its back.
func sentinelKeys(p store.Paths, kind string) []string {
	entries, err := os.ReadDir(p.Warnings())
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range entries {
		name := e.Name()
		if !strings.HasPrefix(name, kind+"-") || !strings.HasSuffix(name, ".warn") {
			continue
		}
		out = append(out, strings.TrimSuffix(strings.TrimPrefix(name, kind+"-"), ".warn"))
	}
	sort.Strings(out)
	return out
}

// shortSID abbreviates a session id for human output (they are UUIDs; the first
// group is enough to tell two conversations apart at a glance).
func shortSID(sid string) string {
	if i := strings.IndexByte(sid, '-'); i > 0 {
		return sid[:i] + "…"
	}
	return truncRunes(sid, 8)
}

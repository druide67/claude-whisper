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
	const usage = "Usage: whisper wake [on|off|status|reset [<session-id>|--all]]"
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
	case "reset":
		return wakeReset(p, args[1:])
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
		// Same honesty as wakeStatus: no kill switch is not the same as armed,
		// and unverifiable (custom WHISPER_DIR) is not the same as absent.
		if h := hookState(p, "Stop", "wake-wait"); h.state != hookPresent && h.state != hookSkipped {
			fmt.Println("Nothing to re-arm: no Stop hook runs `whisper wake-wait`.")
			fmt.Println("  install it with: whisper init <peer-id> --wake")
			return 0
		}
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
	locks := sweepWakeLocks(p)
	fmt.Println("🛑 Autonomous wake DISARMED.")
	fmt.Printf("   Marker: %s\n", off)
	if killed > 0 {
		fmt.Printf("   Watchers signalled: %d\n", killed)
	}
	if stale > 0 {
		fmt.Printf("   Stale records cleaned: %d (watcher already gone)\n", stale)
	}
	if locks > 0 {
		fmt.Printf("   Stale lock files removed: %d\n", locks)
	}
	// The wake sentinels describe a mechanism that is expected to run. Turning it
	// off resolves them — leaving them would nag forever about a deliberate state.
	// Every kind a watcher can raise is listed: a sentinel that outlives the thing
	// it describes is how the whole set lost its credibility.
	//
	// The trip files are NOT cleared: they say a session ran away, and that is a
	// fact `wake off` does not make untrue — `whisper wake reset` is for that.
	for _, kind := range []string{"wake-disarmed", "wake-ambiguous", "wake-no-owner", "wake-no-peer", "wake-no-session", "wake-budget", "wake-unknown-surface"} {
		for _, key := range sentinelKeys(p, kind) {
			warn.Clear(p, kind, key)
		}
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
	} else if h := hookState(p, "Stop", "wake-wait"); h.state == hookSkipped {
		// A custom WHISPER_DIR means the user-scope settings.json says nothing
		// about this bus: unverifiable, which is not the same as absent. Same
		// rule as everywhere else in this codebase — never turn an ignorance
		// into a claim, in either direction.
		fmt.Println("Autonomous wake: ARMED (hook not verifiable for a custom WHISPER_DIR)")
	} else if h.state != hookPresent {
		// The kill switch being absent proves nothing: without the Stop hook,
		// no watcher is ever started and the whole mechanism is inert. Saying
		// ARMED here is the same lie doctor exists to catch, and init.go
		// already refuses to make it — a mechanism reported healthy while
		// silently doing nothing is how one dies unnoticed.
		fmt.Println("Autonomous wake: NOT INSTALLED")
		fmt.Println("  no Stop hook runs `whisper wake-wait` — nothing will ever arm")
		fmt.Println("  install it with: whisper init <peer-id> --wake")
	} else if !h.asyncRewake {
		fmt.Println("Autonomous wake: INSTALLED BUT INERT")
		fmt.Printf("  the Stop hook lacks asyncRewake, so exit 2 wakes nobody: %s\n", h.command)
	} else if !h.binaryOK {
		fmt.Println("Autonomous wake: BROKEN")
		fmt.Printf("  the hook points at a binary that is not there: %s\n", h.binary)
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

	// Sessions locked out by the hard trip. It lasts a full day by default, so
	// `wake status` has to name it: an operator
	// looking at a conversation that stopped waking would otherwise see a
	// perfectly ARMED mechanism and no reason.
	if tripped := wakeTripped(p); len(tripped) > 0 {
		fmt.Println("\nSessions LOCKED OUT (hard wake trip):")
		for _, sid := range tripped {
			fmt.Printf("  ⛔ session %s — no autonomous wake until the hold runs out or a reset\n", shortSID(sid))
		}
		fmt.Println("  → whisper wake reset <session-id>   (or --all)")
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

// wakeReset clears the hard trip that locks a session out of autonomous wake.
//
// The file stays for WHISPER_WAKE_TRIP_HOLD unless someone clears it sooner:
// here, or with `rm`, printed so that an operator facing a runaway need not
// trust the binary that produced it.
func wakeReset(p store.Paths, args []string) int {
	tripped := wakeTripped(p)
	if len(tripped) == 0 {
		fmt.Println("No session is locked out — nothing to reset.")
		return 0
	}
	all := false
	var want string
	for _, a := range args {
		switch a {
		case "--all", "-a":
			all = true
		default:
			want = a
		}
	}
	if !all && want == "" {
		fmt.Println("Sessions locked out by the hard wake trip:")
		for _, sid := range tripped {
			fmt.Printf("  ⛔ %s\n", sid)
		}
		return errf(1, "whisper wake reset: name a session id, or --all")
	}
	cleared := 0
	for _, sid := range tripped {
		if !all && sid != want {
			continue
		}
		// Both locations: a trip written by an older binary must be clearable by
		// this one, or `wake reset` says "no session is locked out" while the
		// session stays locked out.
		removed := false
		for _, dir := range wakeDirs(p) {
			if os.Remove(filepath.Join(dir, sid+".tripped")) == nil {
				removed = true
			}
		}
		if removed {
			cleared++
			warn.Clear(p, "wake-tripped", sid)
			fmt.Printf("✅ %s may wake again.\n", shortSID(sid))
		}
	}
	if cleared == 0 {
		return errf(1, "whisper wake reset: no session %q is locked out", want)
	}
	fmt.Printf("   Same thing without this binary: rm %s\n", filepath.Join(wakeDir(p), "<session-id>.tripped"))
	return 0
}

// --- paths ------------------------------------------------------------------

// wakeOffPath is the kill switch. Its mere existence disarms everything, which
// is why it is an empty-ish plain file and not a key in a JSON config: `touch`
// must be enough, from any shell, with no working binary.
func wakeOffPath(p store.Paths) string { return filepath.Join(p.State(), "wake-off") }

// wakeDir holds one <sid>.lock (held by the watcher for its whole life), one
// <sid>.json record per session — the public "who is armed" view for doctor,
// `wake status` and the menu-bar app — and one <sid>.tripped per session locked
// out by the hard wake budget.
//
// Under run/, not state/, since 27/07/2026: every file here describes a PROCESS
// on THIS machine (a pid, a flock file, a lock-out). The VS Code extension
// declares state/ synchronizable and excludes run/ with a `.stignore` — the same
// split run/claims/ and run/processing/ already follow. Synced, these files
// would replicate one host's locks onto another where nobody holds them: the
// remote flock probe finds them free, doctor reports orphan records, `--fix`
// deletes lock and record, the deletion travels back, and the next Stop hook on
// the ORIGIN machine re-creates the lock and arms a SECOND watcher for a session
// that already has one — the stacking the flock exists to prevent, with two
// possible exit 2 for one message.
func wakeDir(p store.Paths) string { return filepath.Join(p.Root, "run", "wake") }

// legacyWakeDir is where the wake runtime lived before that move. A watcher
// armed by an older binary is still running with its lock and its record in
// there, so every READER looks in both (wakeDirs) and `wake off` / `doctor --fix`
// clean up whichever they find; nothing is ever written there again, so the
// directory empties itself within one WHISPER_WAKE_TTL.
func legacyWakeDir(p store.Paths) string { return filepath.Join(p.State(), "wake") }

// wakeDirs are the directories readers scan, current first.
func wakeDirs(p store.Paths) []string { return []string{wakeDir(p), legacyWakeDir(p)} }

// wakeTripPath is the per-session lock-out written when the daily wake budget
// is exhausted. A plain file for the same reason as the kill switch: it must be
// removable with `rm`, and it must survive everything short of that.
func wakeTripPath(p store.Paths, sid string) string {
	return filepath.Join(wakeDir(p), sid+".tripped")
}

// wakeTripped lists the sessions currently locked out, sorted for stable output.
// Read-only: a trip past its hold is left out, not removed.
func wakeTripped(p store.Paths) []string {
	seen := map[string]bool{}
	var out []string
	for _, dir := range wakeDirs(p) {
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, e := range entries {
			name := e.Name()
			if !strings.HasSuffix(name, ".tripped") {
				continue
			}
			if sid := strings.TrimSuffix(name, ".tripped"); !seen[sid] {
				seen[sid] = true
				if wakeTrippedFor(p, sid, false) {
					out = append(out, sid)
				}
			}
		}
	}
	sort.Strings(out)
	return out
}

// wakeTripHold is how long a hard trip lasts; 0 = until a human clears it.
// Never under 24 h: the daily count that tripped is still full before that,
// and a shorter hold would lift the trip only to write it again.
func wakeTripHold() time.Duration {
	const day, year = 86400, 365 * 86400
	n := envInt("WHISPER_WAKE_TRIP_HOLD", day)
	if n == 0 {
		return 0
	}
	return time.Duration(min(max(n, day), year)) * time.Second
}

// wakeTrippedFor reports whether sid is locked out, wherever the trip file sits
// (a lock-out written by an older binary keeps locking). A trip past its hold
// no longer locks; with lift, it is also removed and its sentinel cleared.
func wakeTrippedFor(p store.Paths, sid string, lift bool) bool {
	hold := wakeTripHold()
	locked, expired := false, false
	for _, dir := range wakeDirs(p) {
		path := filepath.Join(dir, sid+".tripped")
		st, err := os.Stat(path)
		if err != nil {
			continue
		}
		if hold == 0 || time.Since(st.ModTime()) < hold {
			locked = true
			continue
		}
		expired = true
		if lift {
			_ = os.Remove(path)
		}
	}
	if lift && expired && !locked {
		warn.Clear(p, "wake-tripped", sid)
	}
	return locked
}

func wakeLogPath(p store.Paths) string { return filepath.Join(p.State(), "wake.log") }

// deliveryLogPath is written by check-inbox (journal()); read here to correlate
// a requested wake with the delivery that must have followed it.
func deliveryLogPath(p store.Paths) string { return filepath.Join(p.State(), "delivery.log") }

// --- watcher records --------------------------------------------------------

// watcherRecord is run/wake/<sid>.json: which process watches which peer's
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
	var out []watcherRecord
	for _, dir := range wakeDirs(p) {
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, e := range entries {
			if !strings.HasSuffix(e.Name(), ".json") {
				continue
			}
			full := filepath.Join(dir, e.Name())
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
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Peer != out[j].Peer {
			return out[i].Peer < out[j].Peer
		}
		if out[i].SID != out[j].SID {
			return out[i].SID < out[j].SID
		}
		return out[i].path < out[j].path // one sid can appear in both locations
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
//
// The probe never CREATES the lock file: store.TryLock opens with O_CREATE, and
// this function is called for every record by doctor, `wake status` and
// `wake off`, so it used to leave one lock file behind for every record it
// looked at — in a directory nothing ever purges and that every arming watcher
// reads. No file means no watcher ever armed for that session here, which is
// the answer anyway.
//
// The lock is looked up NEXT TO THE RECORD, not in the current wakeDir: during
// the run/wake migration a watcher armed by an older binary holds the lock that
// sits beside its own record, and probing the new location would find no file,
// call a live watcher gone and let a second one arm on that session.
func watcherAlive(p store.Paths, r watcherRecord) bool {
	if r.PID <= 0 || !processAlive(r.PID) {
		return false
	}
	dir := wakeDir(p)
	if r.path != "" {
		dir = filepath.Dir(r.path)
	}
	if !fileExists(filepath.Join(dir, r.SID+".lock")) {
		return false
	}
	if release, free := store.TryLock(filepath.Join(dir, r.SID)); free {
		release()
		return false
	}
	return true
}

// watchedSessions is the set of sessions with a watcher running right now. It
// is the liveness oracle of last resort — see runningSessionCount — because it
// is written by whisper itself on every surface, unlike the native registry.
func watchedSessions(p store.Paths) map[string]bool {
	out := map[string]bool{}
	for _, r := range wakeRecords(p) {
		if watcherAlive(p, r) {
			out[r.SID] = true
		}
	}
	return out
}

func watcherLockPath(p store.Paths, sid string) string {
	return filepath.Join(wakeDir(p), sid+".lock")
}

// acquireWatcherLock takes the per-session watcher lock, retrying briefly.
//
// The retry is not politeness, it is a correctness fix: watcherAlive takes this
// very lock for a few microseconds to decide whether a record is stale, and
// doctor / `wake status` / `wake off` call it for every record on disk. A Stop
// hook arming inside that window used to read the failure as "a sibling watcher
// already holds this session" and exit 0 — one whole turn with no watcher, no
// sentinel, and triggered by the very command an operator runs when they
// suspect the wake path is broken. A real sibling holds the lock for its whole
// life, so it is still refused; a probe is gone within a tick.
func acquireWatcherLock(p store.Paths, sid string) (release func(), ok bool) {
	// Migration window: a watcher armed by an older binary holds the lock in the
	// legacy directory, and taking a lock at the new path would arm a second one
	// for the same session. Probed only if the file is already there — TryLock
	// opens O_CREATE, and re-creating files in the directory we are leaving would
	// keep it alive forever.
	if fileExists(filepath.Join(legacyWakeDir(p), sid+".lock")) {
		if rel, free := store.TryLock(filepath.Join(legacyWakeDir(p), sid)); free {
			rel()
		} else {
			return func() {}, false
		}
	}
	target := filepath.Join(wakeDir(p), sid)
	for i := 0; ; i++ {
		if release, ok = store.TryLock(target); ok {
			return release, true
		}
		if i >= watcherLockRetries {
			return release, false
		}
		time.Sleep(watcherLockRetryDelay)
	}
}

const (
	watcherLockRetries    = 5
	watcherLockRetryDelay = 40 * time.Millisecond
)

// sweepWakeLocks removes the <sid>.lock files no watcher holds any more, and
// returns how many it removed.
//
// A watcher holds its lock for its whole life and never deletes the file, and
// its <sid>.json record is deleted on a clean exit — so the lock is the one
// artefact with no owner and no reaper. On a machine with a few dozen
// conversations a day, the wake directory grew without bound, and it is
// re-read in full by every `wake status`, every doctor run and every watcher
// arming (i.e. at the end of every turn).
//
// The unlink happens while HOLDING the flock, and the holder is re-tested here
// rather than trusted from the listing: a watcher that armed between the count
// and the sweep keeps its lock, and one still between its open and its flock
// fails, retries (acquireWatcherLock) and re-creates the file we unlinked.
func sweepWakeLocks(p store.Paths) int {
	removed := 0
	for _, path := range staleWakeLockPaths(p) {
		release, free := store.TryLock(strings.TrimSuffix(path, ".lock"))
		if !free {
			continue
		}
		if os.Remove(path) == nil {
			removed++
		}
		release()
	}
	return removed
}

// staleWakeLocks counts what sweepWakeLocks would remove, so doctor can report
// before it asks to fix.
func staleWakeLocks(p store.Paths) int { return len(staleWakeLockPaths(p)) }

// staleWakeLockPaths lists the lock files no watcher is holding.
//
// The flock decides, because it is the only thing that proves a holder: the
// kernel releases it when its owner dies. Age used to decide alone, and
// store.TryLock opens the file O_CREATE|O_RDWR without ever writing to it, so
// its mtime is the instant the FIRST watcher of that session armed and nothing
// refreshes it afterwards. Any conversation open longer than
// 2×WHISPER_WAKE_TTL (2 h by default) therefore had `doctor --fix` delete the
// lock its own live watcher was holding — watcherAlive then read the missing
// file as "gone", the record was reported orphan and removed, and the next Stop
// hook created a fresh lock, took it and armed a SECOND watcher on that
// session: the stacking the flock exists to prevent, with two possible exit 2
// for one message.
//
// Age stays as a prefilter, and can now only make the sweep more conservative:
// keeping a lock released a second ago costs one inode, while reporting one
// after every normal watcher expiry would turn doctor into noise.
func staleWakeLockPaths(p store.Paths) []string {
	maxAge := 2 * time.Duration(envInt("WHISPER_WAKE_TTL", 3600)) * time.Second
	cutoff := time.Now().Add(-maxAge)
	var out []string
	for _, dir := range wakeDirs(p) {
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, e := range entries {
			if !strings.HasSuffix(e.Name(), ".lock") {
				continue
			}
			info, err := e.Info()
			if err != nil || info.ModTime().After(cutoff) {
				continue
			}
			full := filepath.Join(dir, e.Name())
			release, free := store.TryLock(strings.TrimSuffix(full, ".lock"))
			if !free {
				continue // a watcher is holding it right now, whatever the date says
			}
			release()
			out = append(out, full)
		}
	}
	return out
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

// wakeHistory is what state/wake.log remembers about ONE session: how many
// wake-ups it asked for and when, and per message how many times it was
// announced. Read once per watcher, in a single bounded pass, because both the
// announcement memory and the wake budget need it and neither may cost a read
// per tick.
type wakeHistory struct {
	at   []time.Time // when each wake-up was requested, in journal order
	msgs map[string]*msgWakes
}

type msgWakes struct {
	n    int
	last time.Time
	peer string
}

func readWakeHistory(p store.Paths, sid string) *wakeHistory {
	h := &wakeHistory{msgs: map[string]*msgWakes{}}
	for _, line := range tailLines(wakeLogPath(p), logTailBytes) {
		var e wakeEntry
		if json.Unmarshal(line, &e) != nil || e.SID != sid {
			continue
		}
		at, err := time.Parse("2006-01-02T15:04:05Z", e.TS)
		if err != nil {
			// A line whose timestamp we cannot read still proves a wake happened;
			// dropping it would silently widen the budget.
			at = time.Time{}
		}
		h.at = append(h.at, at)
		if e.MsgID == "" {
			continue
		}
		w := h.msgs[e.MsgID]
		if w == nil {
			w = &msgWakes{}
			h.msgs[e.MsgID] = w
		}
		w.n++
		w.peer = e.Peer
		if at.After(w.last) {
			w.last = at
		}
	}
	return h
}

// countSince counts the wake-ups this session requested since t. Entries with
// an unreadable timestamp count against every window: a budget that can be
// widened by writing a malformed line is not a budget.
func (h *wakeHistory) countSince(t time.Time) int {
	n := 0
	for _, at := range h.at {
		if at.IsZero() || !at.Before(t) {
			n++
		}
	}
	return n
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

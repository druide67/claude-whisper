package cmd

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/druide67/claude-whisper/internal/msg"
	"github.com/druide67/claude-whisper/internal/multi"
	"github.com/druide67/claude-whisper/internal/store"
)

const otherSID = "11111111-2222-3333-4444-555555555555"

// fakeRegistry points CLAUDE_CONFIG_DIR at a temp config whose session registry
// claims that each sid is owned by a LIVE process (this test binary). Without
// it, "which sessions are running" would depend on the machine running the
// suite — and the ambiguity rule is precisely a function of that count.
func fakeRegistry(t *testing.T, sids ...string) {
	t.Helper()
	dir := t.TempDir()
	sessions := filepath.Join(dir, "sessions")
	if err := os.MkdirAll(sessions, 0o700); err != nil {
		t.Fatal(err)
	}
	for i, sid := range sids {
		rec := map[string]any{"pid": os.Getpid(), "sessionId": sid, "cwd": dir}
		b, _ := json.Marshal(rec)
		name := filepath.Join(sessions, strconv.Itoa(1000+i)+".json")
		if err := os.WriteFile(name, b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("CLAUDE_CONFIG_DIR", dir)
}

// heartbeat records a session of peer in the multi-session registry, as
// check-inbox does on every prompt.
func heartbeat(t *testing.T, p store.Paths, peer, sid, title string) {
	t.Helper()
	ms := multi.Load(p.MultiState(peer))
	ms.Heartbeat(sid, title, time.Now().Unix())
	if err := multi.Save(p.MultiState(peer), ms); err != nil {
		t.Fatal(err)
	}
}

func waitFor(t *testing.T, d time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("condition not met within %s", d)
}

// --- the refusal that matters ----------------------------------------------

// With two conversations running, unaddressed mail belongs to ONE of them, the
// mailbox holder: it is woken, the other is not, and nothing is ambiguous.
func TestWakeWakesOnlyTheHolderForPeerLevelMail(t *testing.T) {
	p := sandbox(t)
	t.Setenv("CLAUDE_CODE_SESSION_ID", testSID)
	fakeRegistry(t, testSID, otherSID)
	proj := initPeer(t, "bob")
	t.Chdir(proj)
	heartbeatAt(t, p, "bob", otherSID, "two", 100) // the oldest: holds the mailbox
	heartbeatAt(t, p, "bob", testSID, "one", 200)
	capture(t, "", func() int { return Send([]string{"-f", "alice", "bob", "who is this for?"}) })

	if out, code := armWatcher(t, "bob"); code == 2 {
		t.Fatalf("the session that does not hold the mailbox must not be woken: %s", out)
	}
	if fileExists(filepath.Join(p.Warnings(), "wake-ambiguous-bob.warn")) {
		t.Error("with a holder the target is not ambiguous")
	}
	if countInbox(p, "bob") != 1 {
		t.Error("the message must still be pending for the holder")
	}
	capture(t, "", func() int { return Holder([]string{"me"}) })
	if _, code := armWatcher(t, "bob"); code != 2 {
		t.Errorf("once designated holder, this session must be woken (got %d)", code)
	}
}

// heartbeatAt records a session with a chosen first heartbeat, which decides
// who is the oldest running session.
func heartbeatAt(t *testing.T, p store.Paths, peer, sid, title string, first int64) {
	t.Helper()
	ms := multi.Load(p.MultiState(peer))
	ms.Heartbeat(sid, title, time.Now().Unix())
	ms.Sessions[sid].FirstSeen = first
	if err := multi.Save(p.MultiState(peer), ms); err != nil {
		t.Fatal(err)
	}
}

func TestWakeWakesOnATargetedMessageEvenWithSeveralSessions(t *testing.T) {
	p := sandbox(t)
	t.Setenv("CLAUDE_CODE_SESSION_ID", testSID)
	fakeRegistry(t, testSID, otherSID)
	proj := initPeer(t, "bob")
	t.Chdir(proj)
	heartbeat(t, p, "bob", testSID, "mine")
	heartbeat(t, p, "bob", otherSID, "theirs")
	// `send` has no flag for session_id — it fills it from the reply chain — so
	// this writes the file the reply path and the transport write.
	putMsg(t, p.Inbox("bob"), &msg.Message{
		ID: "msg-1753500000-a1a1", From: "alice", To: "bob",
		Content: "for you only", Priority: "normal", TTL: 3600, SessionID: testSID,
	})

	out, code := armWatcher(t, "bob")

	if code != 2 {
		t.Fatalf("a message addressed to MY session id must wake me (got %d): %s", code, out)
	}
	if fileExists(filepath.Join(p.Warnings(), "wake-ambiguous-bob.warn")) {
		t.Error("a provably addressed message is not ambiguous")
	}
}

// One running session cannot be mis-addressed: nobody else can claim the
// message, so peer-level mail wakes it.
func TestWakeWakesOnUntargetedMailWithASingleSession(t *testing.T) {
	p := sandbox(t)
	t.Setenv("CLAUDE_CODE_SESSION_ID", testSID)
	fakeRegistry(t, testSID)
	proj := initPeer(t, "bob")
	t.Chdir(proj)
	heartbeat(t, p, "bob", testSID, "")
	capture(t, "", func() int { return Send([]string{"-f", "alice", "bob", "hello"}) })

	if _, code := armWatcher(t, "bob"); code != 2 {
		t.Fatalf("the only running session must be woken (got %d)", code)
	}
}

// A conversation whose window was closed still heartbeats inside
// WHISPER_SESSION_GRACE (36 h by default), so counting heartbeats alone would
// make every peer look crowded and refuse every wake. Only sessions with a live
// process count.
func TestWakeIgnoresSessionsWhoseProcessIsGone(t *testing.T) {
	p := sandbox(t)
	t.Setenv("CLAUDE_CODE_SESSION_ID", testSID)
	fakeRegistry(t, testSID) // otherSID heartbeated, but has no process
	proj := initPeer(t, "bob")
	t.Chdir(proj)
	heartbeat(t, p, "bob", testSID, "mine")
	heartbeat(t, p, "bob", otherSID, "closed window")
	capture(t, "", func() int { return Send([]string{"-f", "alice", "bob", "hello"}) })

	if _, code := armWatcher(t, "bob"); code != 2 {
		t.Fatalf("a dead session must not make the peer ambiguous (got %d)", code)
	}
}

// …and the same must hold when the native registry does not cover this surface
// at all. It used to fall back to raw heartbeats there, so any peer that had
// seen two conversations since yesterday looked permanently crowded and never
// got a single wake-up — while `wake status` and doctor both reported the
// mechanism ARMED and the sentinel claimed several sessions were running.
func TestWakeCountsProcessesNotHeartbeatsWhenTheRegistryIsBlind(t *testing.T) {
	p := sandbox(t)
	t.Setenv("CLAUDE_CODE_SESSION_ID", testSID)
	fakeRegistry(t) // registry readable but empty: it does not know us
	proj := initPeer(t, "bob")
	t.Chdir(proj)
	heartbeat(t, p, "bob", testSID, "mine")
	heartbeat(t, p, "bob", otherSID, "closed an hour ago")
	capture(t, "", func() int { return Send([]string{"-f", "alice", "bob", "hello"}) })

	if _, code := armWatcher(t, "bob"); code != 2 {
		t.Fatalf("a heartbeat is not a running window — the only live session must be woken (got %d)", code)
	}

	// With a watcher really holding the other session's lock, the peer IS
	// crowded, and the sentinel must say which oracle counted.
	release, free := store.TryLock(filepath.Join(wakeDir(p), otherSID))
	if !free {
		t.Fatal("the sibling lock must be free in a fresh sandbox")
	}
	defer release()
	if err := store.AtomicWriteJSON(watcherRecordPath(p, otherSID), watcherRecord{
		PID: os.Getpid(), SID: otherSID, Peer: "bob", Started: time.Now().Unix(),
	}); err != nil {
		t.Fatal(err)
	}
	t.Setenv("WHISPER_WAKE_RETRY", "1") // the first message is settled: announced once
	capture(t, "", func() int { return Send([]string{"-f", "alice", "bob", "and who is THIS for?"}) })
	if _, code := armWatcher(t, "bob"); code == 2 {
		t.Error("two live watchers on one peer is the coin toss the refusal exists for")
	}
	b, err := os.ReadFile(filepath.Join(p.Warnings(), "wake-ambiguous-bob.warn"))
	if err != nil {
		t.Fatalf("the refusal must be on the record: %v", err)
	}
	if !strings.Contains(string(b), "live watcher locks") {
		t.Errorf("the sentinel must say how it counted, or it sends its reader hunting for windows that are closed: %s", b)
	}
}

// A sentinel that only its author can clear outlives its condition forever: a
// watcher dies on TTL or on a closed window, and doctor plus the menu-bar app
// nag about a state nobody can resolve. That is what cost the sentinels their
// credibility in July.
func TestAnyLaterWatcherClearsTheAmbiguitySentinel(t *testing.T) {
	p := sandbox(t)
	t.Setenv("CLAUDE_CODE_SESSION_ID", testSID)
	fakeRegistry(t, testSID)
	proj := initPeer(t, "bob")
	t.Chdir(proj)
	stale := filepath.Join(p.Warnings(), "wake-ambiguous-bob.warn")
	if err := os.MkdirAll(p.Warnings(), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(stale, []byte(`{"kind":"wake-ambiguous"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	// A fresh watcher, an empty inbox: the condition is plainly gone.
	if _, code := armWatcher(t, "bob"); code != 0 {
		t.Fatal("empty inbox, no wake")
	}

	if fileExists(stale) {
		t.Error("a watcher that finds nothing ambiguous must clear the sentinel, whoever wrote it")
	}
}

// A session the registry cannot identify used to disable the process guard for
// the whole TTL: the watcher survived its window by up to an hour, and the
// README's "no process survives the conversation it belongs to" was false on
// that path.
func TestWakeRunsOnAShortLeashWhenItCannotIdentifyItsOwner(t *testing.T) {
	p := sandbox(t)
	t.Setenv("CLAUDE_CODE_SESSION_ID", testSID)
	fakeRegistry(t) // nobody, including us
	proj := initPeer(t, "bob")
	t.Chdir(proj)
	t.Setenv("CLAUDE_CODE_ENTRYPOINT", "")
	t.Setenv("WHISPER_WAKE_TTL", "60")
	t.Setenv("WHISPER_WAKE_BLIND_TTL", "1")
	t.Setenv("WHISPER_WAKE_POLL_MS", "50")

	start := time.Now()
	_, code := captureStderr(t, func() int { return WakeWait([]string{"bob"}) })

	if code != 0 {
		t.Fatalf("empty inbox, no wake (got %d)", code)
	}
	if elapsed := time.Since(start); elapsed > 20*time.Second {
		t.Fatalf("an unidentifiable owner must shorten the leash, not remove it (ran %s of a 60 s TTL)", elapsed)
	}
	if !fileExists(filepath.Join(p.Warnings(), "wake-no-owner-bob.warn")) {
		t.Error("running without a process guard must be on the record")
	}
}

// Every turn ends with a new Stop, so a message the delivery path CONSUMED must
// never be announced again — that is a wake loop with a token bill and nobody
// at the keyboard.
func TestWakeNeverReAnnouncesAMessageThatWasDelivered(t *testing.T) {
	p := sandbox(t)
	t.Setenv("CLAUDE_CODE_SESSION_ID", testSID)
	fakeRegistry(t, testSID)
	proj := initPeer(t, "bob")
	t.Chdir(proj)
	capture(t, "", func() int { return Send([]string{"-f", "alice", "bob", "delivered message"}) })

	if _, code := armWatcher(t, "bob"); code != 2 {
		t.Fatal("first watcher must announce the message")
	}
	// What the woken turn does: check-inbox journals the delivery it made.
	appendLog(deliveryLogPath(p), map[string]any{"sid": testSID, "peer": "bob", "consume": true, "rendered": 1})

	out, code := armWatcher(t, "bob")
	if code == 2 {
		t.Fatalf("a wake that worked must never be repeated: %s", out)
	}
}

// …but a wake-up that reached NOBODY used to spend the message's only
// announcement all the same: a watcher that outlived its window, or a surface
// that could not be woken, journaled the wake, and that conversation was never
// told about the message again — on any later turn, forever. The memory now
// asks the delivery journal whether the wake worked, and retries a bounded
// number of times when it did not.
func TestWakeRetriesAnAnnouncementThatNoDeliveryFollowed(t *testing.T) {
	sandbox(t)
	t.Setenv("CLAUDE_CODE_SESSION_ID", testSID)
	fakeRegistry(t, testSID)
	proj := initPeer(t, "bob")
	t.Chdir(proj)
	t.Setenv("WHISPER_WAKE_RETRY", "2")
	capture(t, "", func() int { return Send([]string{"-f", "alice", "bob", "wake into the void"}) })

	if _, code := armWatcher(t, "bob"); code != 2 {
		t.Fatal("first watcher must announce the message")
	}
	// No delivery journaled: the exit 2 reached nobody.
	if _, code := armWatcher(t, "bob"); code != 2 {
		t.Fatal("a wake with no delivery behind it must get a second chance")
	}
	out, code := armWatcher(t, "bob")
	if code == 2 {
		t.Fatalf("retry is bounded — past WHISPER_WAKE_RETRY it is doctor's problem, not a loop: %s", out)
	}
}

// --- the wake budget ----------------------------------------------------------

// Autonomous wake removed the last brake on the reply path: `send`
// auto-addresses every reply to the session that asked, a session-addressed
// message wakes unconditionally (it must — that is what addressing means), and
// the pair circuit breaker only throttles. Measured at the default settings:
// ~1 message every 30 s, indefinitely, i.e. ~2900 model turns a day with nobody
// at the keyboard.
func TestWakeStopsAtTheHourlyBudget(t *testing.T) {
	p := sandbox(t)
	t.Setenv("CLAUDE_CODE_SESSION_ID", testSID)
	fakeRegistry(t, testSID)
	proj := initPeer(t, "bob")
	t.Chdir(proj)
	t.Setenv("WHISPER_WAKE_BUDGET", "2")
	for i := 0; i < 3; i++ {
		capture(t, "", func() int { return Send([]string{"-f", "alice", "bob", "ping " + strconv.Itoa(i)}) })
		armWatcher(t, "bob")
	}

	out, code := armWatcher(t, "bob")

	if code == 2 {
		t.Fatalf("the hourly budget must refuse the wake past its limit: %s", out)
	}
	if !fileExists(filepath.Join(p.Warnings(), "wake-budget-"+testSID+".warn")) {
		t.Error("spending the budget must be on the record")
	}
	if countInbox(p, "bob") == 0 {
		t.Error("refusing to wake must leave the mail pending for passive delivery")
	}
}

// The hourly budget is a throttle: it reopens as the window slides, and a
// runaway that throttles itself to a message every 30 s still runs all night.
// The daily trip is the brake: it holds for a day, whatever the limits become.
func TestWakeHardTripLocksTheSessionUntilAHumanClearsIt(t *testing.T) {
	p := sandbox(t)
	t.Setenv("CLAUDE_CODE_SESSION_ID", testSID)
	fakeRegistry(t, testSID)
	proj := initPeer(t, "bob")
	t.Chdir(proj)
	t.Setenv("WHISPER_WAKE_TRIP", "2")
	for i := 0; i < 2; i++ {
		capture(t, "", func() int { return Send([]string{"-f", "alice", "bob", "ping " + strconv.Itoa(i)}) })
		armWatcher(t, "bob")
	}

	capture(t, "", func() int { return Send([]string{"-f", "alice", "bob", "one more"}) })
	if _, code := armWatcher(t, "bob"); code == 2 {
		t.Fatal("past the daily trip the session must be locked out")
	}
	if !fileExists(wakeTripPath(p, testSID)) {
		t.Fatal("the trip must be a plain file a human can remove with rm")
	}
	if !fileExists(filepath.Join(p.Warnings(), "wake-tripped-"+testSID+".warn")) {
		t.Error("a locked-out session must be visible to doctor and the menu-bar app")
	}

	// Raising the limit must NOT be enough: the trip holds for its full day
	// unless a human acknowledges the runaway.
	t.Setenv("WHISPER_WAKE_TRIP", "500")
	if _, code := armWatcher(t, "bob"); code == 2 {
		t.Error("the trip must survive a wider limit")
	}

	status, _ := capture(t, "", func() int { return Wake([]string{"status"}) })
	if !strings.Contains(status, "LOCKED OUT") {
		t.Errorf("wake status must name the locked-out session: %s", status)
	}
	if _, code := capture(t, "", func() int { return Wake([]string{"reset", testSID}) }); code != 0 {
		t.Fatal("wake reset must clear the trip")
	}
	if fileExists(wakeTripPath(p, testSID)) || fileExists(filepath.Join(p.Warnings(), "wake-tripped-"+testSID+".warn")) {
		t.Error("reset must remove both the trip file and its sentinel")
	}
	if _, code := armWatcher(t, "bob"); code != 2 {
		t.Error("after the reset the session must wake again")
	}
}

// A '*' broadcast stays in the inbox until every live session has seen it, so
// re-announcing it to a session that already rendered it is the same loop.
func TestWakeDoesNotReAnnounceABroadcastAlreadySeen(t *testing.T) {
	p := sandbox(t)
	t.Setenv("CLAUDE_CODE_SESSION_ID", testSID)
	fakeRegistry(t, testSID)
	proj := initPeer(t, "bob")
	t.Chdir(proj)
	capture(t, "", func() int { return Send([]string{"-f", "alice", "-s", "*", "bob", "everyone"}) })
	m := onlyMsg(t, p, "bob")
	ms := multi.Load(p.MultiState("bob"))
	ms.Heartbeat(testSID, "mine", time.Now().Unix())
	ms.MarkSeen(m.ID, testSID)
	if err := multi.Save(p.MultiState("bob"), ms); err != nil {
		t.Fatal(err)
	}

	if _, code := armWatcher(t, "bob"); code == 2 {
		t.Fatal("a broadcast this session already rendered must not wake it again")
	}
}

// --- arming, records, dedupe ------------------------------------------------

func TestWatcherPublishesItsRecordAndCleansItUp(t *testing.T) {
	p := sandbox(t)
	t.Setenv("CLAUDE_CODE_SESSION_ID", testSID)
	fakeRegistry(t, testSID)
	proj := initPeer(t, "bob")
	t.Chdir(proj)
	t.Setenv("WHISPER_WAKE_TTL", "20")
	t.Setenv("WHISPER_WAKE_POLL_MS", "20")
	if err := store.EnsureDir(p.State()); err != nil {
		t.Fatal(err)
	}

	done := make(chan int, 1)
	go func() { done <- WakeWait([]string{"bob"}) }()

	record := watcherRecordPath(p, testSID)
	waitFor(t, 3*time.Second, func() bool { return fileExists(record) })

	b, err := os.ReadFile(record)
	if err != nil {
		t.Fatal(err)
	}
	var r watcherRecord
	if err := json.Unmarshal(b, &r); err != nil {
		t.Fatalf("the record must be readable by doctor and the menu-bar app: %v", err)
	}
	if r.PID != os.Getpid() || r.Peer != "bob" || r.SID != testSID || r.Started == 0 {
		t.Errorf("record must name the process, the peer and the session: %+v", r)
	}

	// A second Stop hook fires at every turn: the second watcher must DECLINE at
	// once. store.Lock blocks, so this used to pile up one waiting process per
	// turn of the conversation instead.
	start := time.Now()
	if code := WakeWait([]string{"bob"}); code != 0 {
		t.Errorf("a second watcher for the same session must decline (got %d)", code)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Errorf("the second watcher must not queue behind the first (waited %s)", elapsed)
	}

	if err := os.WriteFile(wakeOffPath(p), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if code := <-done; code != 0 {
		t.Errorf("the kill switch must stop the watcher quietly (got %d)", code)
	}
	if fileExists(record) {
		t.Error("a record must not outlive its watcher (doctor would report a phantom watcher)")
	}
}

// The hook lives in ~/.claude/settings.json — user scope, shared by every
// project — so the watcher must find its own peer, not carry one from the
// command line.
func TestWakeWaitResolvesItsPeerFromTheProjectFile(t *testing.T) {
	sandbox(t)
	t.Setenv("CLAUDE_CODE_SESSION_ID", testSID)
	fakeRegistry(t, testSID)
	proj := initPeer(t, "bob")
	t.Chdir(proj)
	capture(t, "", func() int { return Send([]string{"-f", "alice", "bob", "hello"}) })

	t.Setenv("WHISPER_WAKE_TTL", "2")
	t.Setenv("WHISPER_WAKE_POLL_MS", "50")
	out, code := captureStderr(t, func() int { return WakeWait(nil) })

	if code != 2 {
		t.Fatalf("with no argument the peer comes from .whisper-peer (got %d): %s", code, out)
	}
}

func TestWakeWaitWithoutAnyPeerDeclinesQuietly(t *testing.T) {
	p := sandbox(t)
	t.Setenv("CLAUDE_CODE_SESSION_ID", testSID)
	t.Chdir(t.TempDir()) // no .whisper-peer here

	t.Setenv("WHISPER_WAKE_TTL", "2")
	out, code := captureStderr(t, func() int { return WakeWait(nil) })

	if code == 2 {
		t.Fatalf("a watcher that does not know its peer must never wake anyone: %s", out)
	}
	// And it must decline QUIETLY. The hook is user scope, so it runs in every
	// project on the machine, most of which never enrolled a peer: a sentinel
	// per such directory (43 by 03/09/2026) is noise about the normal case, and
	// it buried the warnings that mattered.
	if n := len(sentinelKeys(p, "wake-no-peer")); n != 0 {
		t.Errorf("a directory without a peer is not a defect, yet %d wake-no-peer sentinel(s) were written", n)
	}
}

// --- the operator switch ----------------------------------------------------

func TestWakeOffThenOnTogglesTheKillSwitch(t *testing.T) {
	p := sandbox(t)

	// Only stale records here on purpose: `wake off` SIGTERMs live watchers, and
	// a record naming this test process WITH its flock held would be a live
	// watcher — the suite would kill itself.
	if err := store.AtomicWriteJSON(watcherRecordPath(p, testSID), watcherRecord{
		PID: os.Getpid(), SID: testSID, Peer: "bob", Started: time.Now().Unix(),
	}); err != nil {
		t.Fatal(err)
	}

	out, code := capture(t, "", func() int { return Wake([]string{"off"}) })
	if code != 0 {
		t.Fatalf("wake off exit %d", code)
	}
	if !fileExists(wakeOffPath(p)) {
		t.Fatal("wake off must write the marker every watcher tests first")
	}
	if !strings.Contains(out, "touch ") {
		t.Error("the output must document the shell equivalent — the switch has to work without this binary")
	}
	if fileExists(watcherRecordPath(p, testSID)) {
		t.Error("wake off must clean up the watcher records it disarmed")
	}

	status, _ := capture(t, "", func() int { return Wake([]string{"status"}) })
	if !strings.Contains(status, "DISARMED") {
		t.Errorf("status must say it is off: %s", status)
	}

	if _, code := capture(t, "", func() int { return Wake([]string{"on"}) }); code != 0 {
		t.Fatal("wake on must succeed")
	}
	if fileExists(wakeOffPath(p)) {
		t.Error("wake on must remove the marker")
	}
	status, _ = capture(t, "", func() int { return Wake([]string{"status"}) })
	if !strings.Contains(status, "ARMED") {
		t.Errorf("status must say it is armed: %s", status)
	}
}

// A record whose process is gone (killed watcher, hook timeout) must never pass
// for an armed watcher: it would hide exactly the outage doctor looks for.
func TestWatcherAliveNeedsBothThePidAndTheLock(t *testing.T) {
	p := sandbox(t)

	dead := watcherRecord{PID: 0x7FFFFFFF, SID: otherSID, Peer: "bob"}
	if watcherAlive(p, dead) {
		t.Error("an impossible pid must not be alive")
	}
	// This process IS alive, but nothing holds the session lock: the watcher that
	// wrote this record is gone.
	if watcherAlive(p, watcherRecord{PID: os.Getpid(), SID: otherSID, Peer: "bob"}) {
		t.Error("a live pid without the session flock is a leftover record, not a watcher")
	}
	release, free := store.TryLock(filepath.Join(wakeDir(p), otherSID))
	if !free {
		t.Fatal("the lock must be free in a fresh sandbox")
	}
	defer release()
	if !watcherAlive(p, watcherRecord{PID: os.Getpid(), SID: otherSID, Peer: "bob"}) {
		t.Error("pid alive + lock held = a running watcher")
	}
}

// --- doctor -----------------------------------------------------------------

// Wake-ups that are never followed by a delivery are the failure this audit
// exists for: without the correlation, a dead exit-2 contract is
// indistinguishable from a quiet bus.
func TestDoctorFlagsWakeUpsWithNoDeliveryBehindThem(t *testing.T) {
	p := sandbox(t)
	initPeer(t, "bob")
	for i := 0; i < 3; i++ {
		appendLog(wakeLogPath(p), map[string]any{"sid": testSID, "peer": "bob", "msg_id": "msg-100" + strconv.Itoa(i) + "-aa"})
	}

	out, code := capture(t, "", func() int { return Doctor(nil) })

	if !strings.Contains(out, "NONE followed by a delivery") {
		t.Errorf("doctor must call out the broken wake path: %s", out)
	}
	if code == 0 {
		t.Error("a broken wake mechanism is critical — doctor must exit non-zero")
	}
	if !fileExists(filepath.Join(p.Warnings(), "wake-ineffective.warn")) {
		t.Error("a broken mechanism must leave a sentinel for the menu-bar app")
	}
}

func TestDoctorClearsTheWakeSentinelOnceWakesAreEffective(t *testing.T) {
	p := sandbox(t)
	initPeer(t, "bob")
	for i := 0; i < 3; i++ {
		appendLog(wakeLogPath(p), map[string]any{"sid": testSID, "peer": "bob", "msg_id": "msg-200" + strconv.Itoa(i) + "-aa"})
		appendLog(deliveryLogPath(p), map[string]any{"sid": testSID, "peer": "bob", "consume": true, "rendered": 1})
	}

	out, _ := capture(t, "", func() int { return Doctor(nil) })

	if !strings.Contains(out, "3/3 wake-up(s) followed by a delivery") {
		t.Errorf("doctor must recognise a working mechanism: %s", out)
	}
	if fileExists(filepath.Join(p.Warnings(), "wake-ineffective.warn")) {
		t.Error("a resolved condition must clear its sentinel")
	}
}

// Mail waiting for a RUNNING session while nothing watches its inbox is the
// silent outage: passive delivery still works, so nobody notices for weeks.
func TestDoctorFlagsAPeerWithMailAndNoWatcher(t *testing.T) {
	p := sandbox(t)
	fakeRegistry(t, testSID)
	initPeer(t, "bob")
	heartbeat(t, p, "bob", testSID, "reading")
	capture(t, "", func() int { return Send([]string{"-f", "alice", "bob", "anybody there?"}) })

	out, _ := capture(t, "", func() int { return Doctor(nil) })

	if !strings.Contains(out, "NO watcher armed") {
		t.Errorf("doctor must report the disarmed peer: %s", out)
	}
	if !fileExists(filepath.Join(p.Warnings(), "wake-disarmed-bob.warn")) {
		t.Error("the disarmed peer must leave a sentinel")
	}

	// Arming for that peer resolves it — the watcher clears it itself, so the
	// sentinel cannot outlive the condition until the next doctor run.
	t.Setenv("CLAUDE_CODE_SESSION_ID", testSID)
	t.Setenv("WHISPER_WAKE_TTL", "2")
	t.Setenv("WHISPER_WAKE_POLL_MS", "50")
	captureStderr(t, func() int { return WakeWait([]string{"bob"}) })
	if fileExists(filepath.Join(p.Warnings(), "wake-disarmed-bob.warn")) {
		t.Error("a watcher arming for the peer must clear the sentinel")
	}
}

func TestDoctorRemovesOrphanWatcherRecords(t *testing.T) {
	p := sandbox(t)
	initPeer(t, "bob")
	if err := store.AtomicWriteJSON(watcherRecordPath(p, otherSID), watcherRecord{
		PID: 0x7FFFFFFF, SID: otherSID, Peer: "bob", Started: time.Now().Unix(),
	}); err != nil {
		t.Fatal(err)
	}

	out, _ := capture(t, "", func() int { return Doctor([]string{"--fix", "--yes"}) })

	if !strings.Contains(out, "orphan watcher record") {
		t.Errorf("doctor must report a record whose process is gone: %s", out)
	}
	if fileExists(watcherRecordPath(p, otherSID)) {
		t.Error("--fix must remove the orphan record")
	}
}

// --- hook installation ------------------------------------------------------

func TestInitInstallsBothHooksAndStaysIdempotent(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("WHISPER_DIR", filepath.Join(home, ".claude-whisper"))
	proj := t.TempDir()

	capture(t, "", func() int { return Init([]string{"bob", proj, "--wake"}) })
	capture(t, "", func() int { return Init([]string{"bob", proj, "--wake"}) }) // twice: no duplicates

	ups, stop := readHooks(t, filepath.Join(home, ".claude", "settings.json"))
	if len(ups) != 1 || !strings.HasSuffix(ups[0], " check-inbox") {
		t.Fatalf("UserPromptSubmit hooks = %v", ups)
	}
	if len(stop) != 1 || !strings.HasSuffix(stop[0], " wake-wait") {
		t.Fatalf("Stop hooks = %v", stop)
	}
	// No peer-id in the command: settings.json is user scope, so a frozen peer-id
	// would point every project's sessions at one inbox.
	if fields := strings.Fields(stop[0]); len(fields) != 2 {
		t.Errorf("the wake hook must carry no peer argument: %q", stop[0])
	}
}

func TestInitStopHookCarriesTheAsyncRewakeContract(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("WHISPER_DIR", filepath.Join(home, ".claude-whisper"))
	t.Setenv("WHISPER_WAKE_TTL", "1200")

	capture(t, "", func() int { return Init([]string{"bob", t.TempDir(), "--wake"}) })

	b, err := os.ReadFile(filepath.Join(home, ".claude", "settings.json"))
	if err != nil {
		t.Fatal(err)
	}
	var root struct {
		Hooks map[string][]struct {
			Hooks []map[string]any `json:"hooks"`
		} `json:"hooks"`
	}
	if err := json.Unmarshal(b, &root); err != nil {
		t.Fatal(err)
	}
	h := root.Hooks["Stop"][0].Hooks[0]
	// Without BOTH keys the hook is just a process that delays the end of a turn:
	// async detaches it, asyncRewake is what turns its exit code 2 into a turn.
	if h["async"] != true || h["asyncRewake"] != true {
		t.Errorf("Stop hook must be async + asyncRewake: %v", h)
	}
	// The platform timeout must outlast the watcher's own TTL, or the watcher is
	// killed before it can clean up its record.
	if to, _ := h["timeout"].(float64); int(to) <= 1200 {
		t.Errorf("hook timeout (%v) must exceed WHISPER_WAKE_TTL (1200)", h["timeout"])
	}
	// The other half of the contract is what a HUMAN reads: without these keys a
	// turn nobody asked for is announced as "Stop hook feedback", and the only way
	// to learn that a whisper caused it is to open the conversation.
	if s, _ := h["rewakeSummary"].(string); !strings.Contains(s, "whisper") {
		t.Errorf("the notification must name whisper, not the hook mechanism: %v", h["rewakeSummary"])
	}
	if body, _ := h["rewakeMessage"].(string); !strings.Contains(body, "NOBODY typed a prompt") {
		t.Errorf("the rewake body must carry the banner's framing — it may be shown INSTEAD of it: %v", h["rewakeMessage"])
	}
}

// Autonomous wake is opt-in. settings.json is USER scope, so installing the
// Stop hook while initialising one new project would arm the mechanism for
// every session of every project on the machine — `claude -p` cron jobs
// included — and it makes the model spend a turn with nobody at the keyboard.
// That is asked for, not inherited from an unrelated `init`.
func TestInitLeavesTheWakeHookAloneUnlessAsked(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("WHISPER_DIR", filepath.Join(home, ".claude-whisper"))

	out, _ := capture(t, "", func() int { return Init([]string{"bob", t.TempDir()}) })

	ups, stop := readHooks(t, filepath.Join(home, ".claude", "settings.json"))
	if len(ups) != 1 {
		t.Errorf("delivery hook must still be installed: %v", ups)
	}
	if len(stop) != 0 {
		t.Errorf("autonomous wake must be opt-in: %v", stop)
	}
	if !strings.Contains(out, "--wake") {
		t.Errorf("init must say how to opt in: %s", out)
	}

	// The old spelling still means what it said.
	capture(t, "", func() int { return Init([]string{"bob", t.TempDir(), "--no-wake"}) })
	if _, stop := readHooks(t, filepath.Join(home, ".claude", "settings.json")); len(stop) != 0 {
		t.Errorf("--no-wake must still leave the Stop event alone: %v", stop)
	}
}

// --- hooks that are registered but inert -------------------------------------

// A hook line that names the right subcommand and points at a binary that is
// gone: the bus is mute, `whisper init` cannot repair it (upsertHook refuses to
// touch an event another binary owns), and doctor used to print a green tick.
// The first real sign was a stale last_seen, a week later.
func TestDoctorFailsAHookWhoseBinaryIsGone(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("WHISPER_DIR", filepath.Join(home, ".claude-whisper"))
	p := store.New()
	writeSettings(t, home, `{"hooks":{
		"UserPromptSubmit":[{"matcher":"","hooks":[{"type":"command","command":"`+home+`/gone/whisper check-inbox"}]}]}}`)

	out, code := capture(t, "", func() int { return Doctor(nil) })

	if !strings.Contains(out, "binary that does not exist") {
		t.Errorf("doctor must refuse to call a hook installed when its binary is gone: %s", out)
	}
	if code == 0 {
		t.Error("a mute delivery path is critical")
	}
	if !fileExists(filepath.Join(p.Warnings(), "hook-binary-missing-UserPromptSubmit.warn")) {
		t.Error("the menu-bar app needs a sentinel for this one")
	}
}

// asyncRewake is the only key that turns exit code 2 into a new turn ("If true,
// hook runs in background and wakes the model on exit code 2", hook schema
// 2.1.211-2.1.219). A Stop hook without it runs the watcher and throws its
// verdict away — and the POC of 26/07/2026 was run with a hand-written hook, so
// this shape exists in the wild.
func TestDoctorFailsAWakeHookWithoutAsyncRewake(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("WHISPER_DIR", filepath.Join(home, ".claude-whisper"))
	p := store.New()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	writeSettings(t, home, `{"hooks":{
		"Stop":[{"matcher":"","hooks":[{"type":"command","command":"`+self+` wake-wait","async":true}]}]}}`)

	out, code := capture(t, "", func() int { return Doctor(nil) })

	if !strings.Contains(out, "WITHOUT asyncRewake") {
		t.Errorf("doctor must call out a Stop hook that cannot wake anything: %s", out)
	}
	if code == 0 {
		t.Error("a wake hook that wakes nothing is critical")
	}
	if !fileExists(filepath.Join(p.Warnings(), "wake-hook-inert.warn")) {
		t.Error("an inert wake hook must leave a sentinel")
	}
}

// `doctor --fix --yes` runs unattended, and the wake hook is user scope: arming
// a mechanism that makes the model take turns by itself, across every project
// on the machine, must never be a side effect of a repair. Absent is the normal
// state, so it is not a defect either.
func TestDoctorNeitherFlagsNorInstallsAMissingWakeHook(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("WHISPER_DIR", filepath.Join(home, ".claude-whisper"))
	p := store.New()
	proj := t.TempDir()
	capture(t, "", func() int { return Init([]string{"bob", proj}) }) // no --wake
	t.Chdir(proj)
	capture(t, "", func() int { return Send([]string{"-f", "alice", "bob", "waiting"}) })
	fakeRegistry(t, testSID)
	heartbeat(t, p, "bob", testSID, "reading")

	out, _ := capture(t, "", func() int { return Doctor([]string{"--fix", "--yes"}) })

	if _, stop := readHooks(t, filepath.Join(home, ".claude", "settings.json")); len(stop) != 0 {
		t.Errorf("doctor --fix must never arm autonomous wake: %v", stop)
	}
	if !strings.Contains(out, "opt in with") {
		t.Errorf("doctor must say how to opt in rather than treat it as a defect: %s", out)
	}
	if fileExists(filepath.Join(p.Warnings(), "wake-disarmed-bob.warn")) {
		t.Error("with no wake hook there is nothing to arm — one sentinel per waiting peer would be pure noise")
	}
}

func writeSettings(t *testing.T, home, body string) {
	t.Helper()
	dir := filepath.Join(home, ".claude")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "settings.json"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

// --- lock hygiene -------------------------------------------------------------

// The liveness probe used to CREATE the lock file it was testing (O_CREATE), and
// it runs for every record on disk in doctor, `wake status` and `wake off`. In a
// directory nothing ever purges, and that every arming watcher re-reads.
func TestWatcherAliveProbeCreatesNothing(t *testing.T) {
	p := sandbox(t)
	if err := store.EnsureDir(wakeDir(p)); err != nil {
		t.Fatal(err)
	}

	if watcherAlive(p, watcherRecord{PID: os.Getpid(), SID: otherSID, Peer: "bob"}) {
		t.Fatal("no lock file means no watcher")
	}

	if fileExists(watcherLockPath(p, otherSID)) {
		t.Error("probing liveness must not leave a lock file behind")
	}
}

// A watcher holds its lock for its whole life and never deletes the file, and
// its .json record is deleted on a clean exit — so the lock is the one artefact
// with no owner and no reaper.
func TestStaleLockFilesAreSweptByWakeOff(t *testing.T) {
	p := sandbox(t)
	if err := store.EnsureDir(wakeDir(p)); err != nil {
		t.Fatal(err)
	}
	t.Setenv("WHISPER_WAKE_TTL", "60")
	old := watcherLockPath(p, otherSID)
	if err := os.WriteFile(old, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	// Older than twice the TTL: its holder cannot still be running.
	past := time.Now().Add(-10 * time.Minute)
	if err := os.Chtimes(old, past, past); err != nil {
		t.Fatal(err)
	}
	fresh := watcherLockPath(p, testSID)
	if err := os.WriteFile(fresh, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	capture(t, "", func() int { return Wake([]string{"off"}) })

	if fileExists(old) {
		t.Error("a lock file older than any possible watcher must be swept")
	}
	if !fileExists(fresh) {
		t.Error("a lock young enough to still be held must be left alone")
	}
}

// …but the date is not evidence of anything: store.TryLock opens the lock file
// without ever writing to it, so its mtime is the instant the FIRST watcher of
// that session armed. A conversation open longer than 2×WHISPER_WAKE_TTL has a
// lock older than the cutoff while its watcher is holding it, and sweeping that
// one let the next Stop hook arm a SECOND watcher on the same session.
func TestSweepLeavesTheLockOfAWatcherThatHoldsIt(t *testing.T) {
	p := sandbox(t)
	if err := store.EnsureDir(wakeDir(p)); err != nil {
		t.Fatal(err)
	}
	t.Setenv("WHISPER_WAKE_TTL", "60")

	// A watcher armed two hours ago and is still running: it holds the flock, and
	// nothing has touched the file since it was created.
	release, free := store.TryLock(filepath.Join(wakeDir(p), testSID))
	if !free {
		t.Fatal("the lock must be free in a fresh sandbox")
	}
	defer release()
	held := watcherLockPath(p, testSID)
	past := time.Now().Add(-2 * time.Hour)
	if err := os.Chtimes(held, past, past); err != nil {
		t.Fatal(err)
	}

	if n := staleWakeLocks(p); n != 0 {
		t.Errorf("doctor must not offer to remove a lock somebody holds (offered %d)", n)
	}
	if n := sweepWakeLocks(p); n != 0 {
		t.Errorf("sweeping a held lock lets a second watcher arm on the same session (removed %d)", n)
	}
	if !fileExists(held) {
		t.Fatal("the lock of a live watcher must survive the sweep")
	}
	// What the removal really costs: the record of the watcher still holding it
	// reads as orphan, doctor deletes it, and watchedSessions undercounts.
	if !watcherAlive(p, watcherRecord{PID: os.Getpid(), SID: testSID, Peer: "bob"}) {
		t.Error("a watcher whose lock was swept can no longer prove it is alive")
	}
}

// --- run/wake: process state never sits in the synced half of the tree --------

// The VS Code extension declares state/ synchronizable and writes run/.stignore
// so Syncthing skips run/. A pid, a flock file and a lock-out describe ONE
// machine: replicated, the remote finds locks nobody holds, doctor calls the
// records orphan and --fix deletes them, the deletion travels back, and the next
// Stop hook on the origin machine arms a SECOND watcher on a session that
// already has one.
func TestWakeRuntimeNeverLandsInTheSyncedHalfOfTheTree(t *testing.T) {
	p := sandbox(t)
	t.Setenv("CLAUDE_CODE_SESSION_ID", testSID)
	fakeRegistry(t, testSID)
	proj := initPeer(t, "bob")
	t.Chdir(proj)
	capture(t, "", func() int { return Send([]string{"-f", "alice", "bob", "wake me"}) })

	if _, code := armWatcher(t, "bob"); code != 2 {
		t.Fatalf("the watcher must arm and signal (got %d)", code)
	}
	if !fileExists(filepath.Join(p.Root, "run", "wake", testSID+".lock")) {
		t.Error("the watcher lock belongs under run/, next to run/claims and run/processing")
	}
	if fileExists(filepath.Join(p.State(), "wake")) {
		t.Error("nothing local to this host may live under state/ — it is the half a two-machine setup synchronizes")
	}
}

// Migration: a watcher armed by the previous layout is still running with its
// record, its lock and possibly its lock-out under state/wake. Every reader has
// to keep seeing them, or `wake off` leaves a runaway armed and `wake reset`
// answers "nothing to reset" to a session that is still locked out.
func TestWakeStillSeesTheWatchersLeftUnderState(t *testing.T) {
	p := sandbox(t)
	legacy := filepath.Join(p.State(), "wake") // where they were written before
	if err := store.EnsureDir(legacy); err != nil {
		t.Fatal(err)
	}
	// A record with no lock beside it: its watcher is gone (this is also what
	// keeps the suite from SIGTERMing itself — a live record would name us).
	if err := store.AtomicWriteJSON(filepath.Join(legacy, otherSID+".json"), watcherRecord{
		PID: os.Getpid(), SID: otherSID, Peer: "bob", Started: time.Now().Unix(),
	}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(legacy, testSID+".tripped"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}

	if !wakeTrippedFor(p, testSID, false) {
		t.Error("a lock-out written by the older binary must keep locking that session out")
	}
	status, _ := capture(t, "", func() int { return Wake([]string{"status"}) })
	if !strings.Contains(status, "bob") || !strings.Contains(status, "GONE") {
		t.Errorf("wake status must still report the watcher records left behind: %s", status)
	}
	if !strings.Contains(status, "LOCKED OUT") {
		t.Errorf("wake status must still report the lock-out: %s", status)
	}

	capture(t, "", func() int { return Wake([]string{"reset", testSID}) })
	if wakeTrippedFor(p, testSID, false) {
		t.Error("wake reset must be able to clear a trip wherever it was written")
	}
	capture(t, "", func() int { return Wake([]string{"off"}) })
	if fileExists(filepath.Join(legacy, otherSID+".json")) {
		t.Error("wake off must clean up the stale records it found, whichever layout wrote them")
	}
}

// The other half of the migration: while an older watcher is alive, arming a new
// one at the new path would put TWO watchers on one session — the stacking the
// per-session flock exists to prevent.
func TestArmingRefusesWhileALegacyWatcherHoldsItsLock(t *testing.T) {
	p := sandbox(t)
	release, free := store.TryLock(filepath.Join(p.State(), "wake", testSID))
	if !free {
		t.Fatal("the legacy lock must be free in a fresh sandbox")
	}
	defer release()

	if _, ok := acquireWatcherLock(p, testSID); ok {
		t.Error("a watcher from the previous layout still holds this session: nothing may arm beside it")
	}
}

// A binary reinstalled elsewhere used to be appended as a SECOND hook for the
// same event, so both ran forever — and the stale one is usually the dead path.
func TestUpsertHookDoesNotDuplicateAcrossBinaryPaths(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("WHISPER_DIR", filepath.Join(home, ".claude-whisper"))
	settings := filepath.Join(home, ".claude", "settings.json")
	if err := os.MkdirAll(filepath.Dir(settings), 0o755); err != nil {
		t.Fatal(err)
	}
	existing := `{"hooks":{"Stop":[{"matcher":"","hooks":[{"type":"command","command":"/somewhere/else/whisper wake-wait","async":true}]}]}}`
	if err := os.WriteFile(settings, []byte(existing), 0o644); err != nil {
		t.Fatal(err)
	}

	status := installWakeHook(store.New())

	if !strings.Contains(status, "already configured") {
		t.Errorf("status must say the event is taken, got %q", status)
	}
	_, stop := readHooks(t, settings)
	if len(stop) != 1 {
		t.Errorf("no second wake hook may be appended: %v", stop)
	}
}

// readHooks returns the commands registered under UserPromptSubmit and Stop.
func readHooks(t *testing.T, settings string) (ups, stop []string) {
	t.Helper()
	b, err := os.ReadFile(settings)
	if err != nil {
		t.Fatalf("read %s: %v", settings, err)
	}
	var root struct {
		Hooks map[string][]struct {
			Hooks []struct {
				Command string `json:"command"`
			} `json:"hooks"`
		} `json:"hooks"`
	}
	if err := json.Unmarshal(b, &root); err != nil {
		t.Fatalf("settings.json must stay valid JSON: %v", err)
	}
	collect := func(event string) []string {
		var out []string
		for _, entry := range root.Hooks[event] {
			for _, h := range entry.Hooks {
				out = append(out, h.Command)
			}
		}
		return out
	}
	return collect("UserPromptSubmit"), collect("Stop")
}

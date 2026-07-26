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

// A message addressed to the PEER while two conversations are running is a
// coin toss (measured 26/07/2026: 33 % of verifiable deliveries reached the
// wrong session of the right peer). Passive delivery at least loses that race
// to a human who is reading; a watcher must not automate the draw.
func TestWakeRefusesToWakeOnAnAmbiguousTarget(t *testing.T) {
	p := sandbox(t)
	t.Setenv("CLAUDE_CODE_SESSION_ID", testSID)
	fakeRegistry(t, testSID, otherSID)
	proj := initPeer(t, "bob")
	t.Chdir(proj)
	heartbeat(t, p, "bob", testSID, "one")
	heartbeat(t, p, "bob", otherSID, "two")
	capture(t, "", func() int { return Send([]string{"-f", "alice", "bob", "who is this for?"}) })

	out, code := armWatcher(t, "bob")

	if code == 2 {
		t.Fatalf("an untargeted message must NOT wake one of two running sessions: %s", out)
	}
	if !fileExists(filepath.Join(p.Warnings(), "wake-ambiguous-bob.warn")) {
		t.Error("the refusal must be on the record (wake-ambiguous sentinel)")
	}
	if countInbox(p, "bob") != 1 {
		t.Error("refusing to wake must leave the message pending for passive delivery")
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

// Every turn ends with a new Stop, so a message the delivery path does not
// consume would be announced again at every turn — a wake loop with a token
// bill and nobody at the keyboard.
func TestWakeAnnouncesAMessageOnlyOncePerSession(t *testing.T) {
	sandbox(t)
	t.Setenv("CLAUDE_CODE_SESSION_ID", testSID)
	fakeRegistry(t, testSID)
	proj := initPeer(t, "bob")
	t.Chdir(proj)
	capture(t, "", func() int { return Send([]string{"-f", "alice", "bob", "stuck message"}) })

	if _, code := armWatcher(t, "bob"); code != 2 {
		t.Fatal("first watcher must announce the message")
	}
	// The message is deliberately NOT delivered (no check-inbox in between).
	out, code := armWatcher(t, "bob")
	if code == 2 {
		t.Fatalf("the same message must not wake the same session twice: %s", out)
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

func TestWakeWaitWithoutAnyPeerWarnsAndNeverWakes(t *testing.T) {
	p := sandbox(t)
	t.Setenv("CLAUDE_CODE_SESSION_ID", testSID)
	t.Chdir(t.TempDir()) // no .whisper-peer here

	t.Setenv("WHISPER_WAKE_TTL", "2")
	out, code := captureStderr(t, func() int { return WakeWait(nil) })

	if code == 2 {
		t.Fatalf("a watcher that does not know its peer must never wake anyone: %s", out)
	}
	if len(sentinelKeys(p, "wake-no-peer")) == 0 {
		t.Error("declining must leave a fail-loud sentinel")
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

	capture(t, "", func() int { return Init([]string{"bob", proj}) })
	capture(t, "", func() int { return Init([]string{"bob", proj}) }) // twice: no duplicates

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

	capture(t, "", func() int { return Init([]string{"bob", t.TempDir()}) })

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
}

func TestInitNoWakeSkipsTheStopHook(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("WHISPER_DIR", filepath.Join(home, ".claude-whisper"))

	capture(t, "", func() int { return Init([]string{"bob", t.TempDir(), "--no-wake"}) })

	ups, stop := readHooks(t, filepath.Join(home, ".claude", "settings.json"))
	if len(ups) != 1 {
		t.Errorf("delivery hook must still be installed: %v", ups)
	}
	if len(stop) != 0 {
		t.Errorf("--no-wake must leave the Stop event alone: %v", stop)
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

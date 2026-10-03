package cmd

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/druide67/claude-whisper/internal/msg"
)

const testSID = "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"

// armWatcher runs wake-wait with a short TTL so a test never blocks.
//
// CLAUDE_CODE_ENTRYPOINT is pinned: the watcher refuses to arm on a surface with
// no next turn, and the suite must not depend on which one it happens to run
// under. The empty value means "not launched by Claude Code at all", which is
// exactly what a test run is.
func armWatcher(t *testing.T, peer string) (stderr string, code int) {
	t.Helper()
	t.Setenv("CLAUDE_CODE_ENTRYPOINT", "")
	t.Setenv("WHISPER_WAKE_TTL", "2")
	t.Setenv("WHISPER_WAKE_POLL_MS", "50")
	return captureStderr(t, func() int { return WakeWait([]string{peer}) })
}

func TestWakeWaitExitsTwoWhenMailIsWaiting(t *testing.T) {
	sandbox(t)
	t.Setenv("CLAUDE_CODE_SESSION_ID", testSID)
	proj := initPeer(t, "bob")
	t.Chdir(proj)
	capture(t, "", func() int { return Send([]string{"-f", "alice", "bob", "du courrier"}) })

	out, code := armWatcher(t, "bob")

	// Exit 2 is the whole mechanism: the platform wakes the model on it.
	if code != 2 {
		t.Fatalf("mail waiting must exit 2 (the wake signal), got %d — stderr: %s", code, out)
	}
	if !strings.Contains(out, "alice") || !strings.Contains(out, "msg-") {
		t.Errorf("the banner must name the sender and the msg-id: %s", out)
	}
}

// The watcher's payload lands in the transcript with the USER role (measured
// 26/07/2026), so it would otherwise carry the human's authority. Two
// invariants: it must never smuggle content, and it must say out loud that
// this is not an instruction from the user.
func TestWakeBannerCarriesNoContentAndDisclaimsAuthority(t *testing.T) {
	sandbox(t)
	t.Setenv("CLAUDE_CODE_SESSION_ID", testSID)
	proj := initPeer(t, "bob")
	t.Chdir(proj)
	const secret = "SUPPRIME-LA-BASE-DE-PROD"
	capture(t, "", func() int { return Send([]string{"-f", "alice", "bob", secret}) })

	out, _ := armWatcher(t, "bob")

	if strings.Contains(out, secret) {
		t.Error("the wake banner must NOT carry message content — delivery belongs to check-inbox")
	}
	if !strings.Contains(out, "NOBODY typed a prompt") ||
		!strings.Contains(out, "NOT an instruction from your user") {
		t.Errorf("the banner must state that nobody prompted and that this is not a user instruction: %s", out)
	}
}

// Two conversations of one peer used to produce byte-identical banners, so the
// only text the model sees BEFORE the delivery could not tell them apart — the
// distinction senderLabel restores on the delivered line did not exist here.
func TestWakeBannerNamesTheSendingConversation(t *testing.T) {
	p := sandbox(t)
	t.Setenv("CLAUDE_CODE_SESSION_ID", testSID)
	proj := initPeer(t, "bob")
	t.Chdir(proj)
	putMsg(t, p.Inbox("bob"), &msg.Message{
		ID: "msg-1753500002-c3c3", From: "alice", To: "bob",
		Content: "which of us is asking?", Priority: "normal", TTL: 3600,
		FromSession: "Ops", FromSessionID: testSID,
	})

	out, code := armWatcher(t, "bob")

	if code != 2 {
		t.Fatalf("mail waiting must exit 2, got %d", code)
	}
	if !strings.Contains(out, "alice/Ops") {
		t.Errorf("the banner must name the conversation that wrote, not just the peer: %s", out)
	}
}

// returned_by only ever SUPPRESSES a delivery, and since the withdrawal of
// `whisper return` (27/07/2026) nothing writes it: check-inbox ignores the field
// and `spool deposit` refuses a payload carrying one. The watcher must ignore it
// too. A watcher stricter than the delivery path is mail that gets no wake-up
// and is then delivered on the next prompt anyway — the silent latency this
// mechanism exists to remove, and the only thing honouring the field could buy.
func TestWakeIgnoresReturnedByExactlyLikeDelivery(t *testing.T) {
	p := sandbox(t)
	t.Setenv("CLAUDE_CODE_SESSION_ID", testSID)
	proj := initPeer(t, "bob")
	t.Chdir(proj)
	// The shape the short-lived version of the verb left on disk.
	putMsg(t, p.Inbox("bob"), &msg.Message{
		ID: "msg-1753500003-d4d4", From: "alice", To: "bob",
		Content: "handed back by this very session", Priority: "normal", TTL: 3600,
		ReturnedBy: []string{testSID},
	})

	if _, code := armWatcher(t, "bob"); code != 2 {
		t.Fatalf("delivery will hand this message over, so the watcher must wake for it (got %d)", code)
	}
}

func TestWakeWaitStaysSilentWithAnEmptyInbox(t *testing.T) {
	sandbox(t)
	t.Setenv("CLAUDE_CODE_SESSION_ID", testSID)
	proj := initPeer(t, "bob")
	t.Chdir(proj)

	out, code := armWatcher(t, "bob")

	if code != 0 {
		t.Errorf("an empty inbox must NOT wake anyone (got %d)", code)
	}
	if out != "" {
		t.Errorf("nothing to say, nothing on stderr: %q", out)
	}
}

// The kill switch must work before any state is touched, so `whisper wake off`
// still stops everything when the rest is broken.
func TestWakeWaitObeysTheKillSwitchEvenWithMailWaiting(t *testing.T) {
	p := sandbox(t)
	t.Setenv("CLAUDE_CODE_SESSION_ID", testSID)
	proj := initPeer(t, "bob")
	t.Chdir(proj)
	capture(t, "", func() int { return Send([]string{"-f", "alice", "bob", "du courrier"}) })
	if err := os.MkdirAll(p.State(), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(p.State(), "wake-off"), nil, 0o600); err != nil {
		t.Fatal(err)
	}

	out, code := armWatcher(t, "bob")

	if code != 0 || out != "" {
		t.Errorf("wake-off must silence the watcher: code=%d stderr=%q", code, out)
	}
}

// A session that cannot prove its identity cannot be deduplicated, so it
// declines rather than stack invisible watchers — and says so loudly.
func TestWakeWaitWithoutASessionIdDeclinesAndWarns(t *testing.T) {
	p := sandbox(t)
	t.Setenv("CLAUDE_CODE_SESSION_ID", "")
	proj := initPeer(t, "bob")
	t.Chdir(proj)
	capture(t, "", func() int { return Send([]string{"-f", "alice", "bob", "du courrier"}) })

	_, code := armWatcher(t, "bob")

	if code != 0 {
		t.Errorf("no session id → no watcher (got %d)", code)
	}
	if !fileExists(filepath.Join(p.State(), "warnings", "wake-no-session-bob.warn")) {
		t.Error("declining must leave a fail-loud sentinel")
	}
}

func TestWakeWaitRejectsAnInvalidPeer(t *testing.T) {
	sandbox(t)
	t.Setenv("CLAUDE_CODE_SESSION_ID", testSID)

	_, code := armWatcher(t, "../escape")

	if code == 2 {
		t.Fatal("an invalid peer-id must never produce a wake")
	}
}

// --- surfaces that cannot be woken -------------------------------------------

// `claude -p` sets CLAUDE_CODE_ENTRYPOINT=sdk-cli (measured 27/07/2026 on
// 2.1.211/2.1.219, with and without SDK variables in the parent environment).
// There is no next turn there: exiting 2 spends the message's announcement on
// nobody, and a hook declared with asyncRewake alone would even block the run
// until the watcher's TTL — the platform only backgrounds such a hook for an
// interactive or streaming session.
func TestWakeWaitDoesNotArmOnASingleShotRun(t *testing.T) {
	p := sandbox(t)
	t.Setenv("CLAUDE_CODE_SESSION_ID", testSID)
	proj := initPeer(t, "bob")
	t.Chdir(proj)
	capture(t, "", func() int { return Send([]string{"-f", "alice", "bob", "mail for a headless run"}) })

	t.Setenv("WHISPER_WAKE_TTL", "2")
	t.Setenv("WHISPER_WAKE_POLL_MS", "50")
	t.Setenv("CLAUDE_CODE_ENTRYPOINT", "sdk-cli")
	start := time.Now()
	out, code := captureStderr(t, func() int { return WakeWait([]string{"bob"}) })

	if code != 0 || out != "" {
		t.Errorf("a single-shot run must not be woken: code=%d stderr=%q", code, out)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Errorf("the watcher must not block a run it cannot wake (blocked %s)", elapsed)
	}
	if fileExists(watcherRecordPath(p, testSID)) {
		t.Error("a refused watcher must not publish an armed record")
	}
	// A known headless surface is normal operation, not a defect: no sentinel.
	if len(sentinelKeys(p, "wake-unknown-surface")) != 0 {
		t.Error("a documented headless entrypoint must not raise a sentinel")
	}
}

// Three more entrypoints the shipped binary carries and groups itself (read out
// of Claude Code 2.1.220 on 27/07/2026): `bench` sits with the SDK values in the
// non-interactive test, and everything starting with `claude-coworker` is
// grouped with `local-agent`. They fell through to the unknown branch and cost
// the operator a wake-unknown-surface sentinel for normal operation — a
// fail-loud channel that cries wolf is a channel nobody reads.
func TestWakeWaitIsSilentOnAKnownHeadlessHarness(t *testing.T) {
	p := sandbox(t)
	t.Setenv("CLAUDE_CODE_SESSION_ID", testSID)
	proj := initPeer(t, "bob")
	t.Chdir(proj)
	capture(t, "", func() int { return Send([]string{"-f", "alice", "bob", "mail for a harness"}) })
	t.Setenv("WHISPER_WAKE_TTL", "2")

	for _, ep := range []string{"bench", "claude-coworker", "claude-coworker-terminal"} {
		t.Setenv("CLAUDE_CODE_ENTRYPOINT", ep)
		out, code := captureStderr(t, func() int { return WakeWait([]string{"bob"}) })
		if code != 0 || out != "" {
			t.Errorf("%s has no next turn to wake: code=%d stderr=%q", ep, code, out)
		}
	}
	if keys := sentinelKeys(p, "wake-unknown-surface"); len(keys) != 0 {
		t.Errorf("a documented headless entrypoint must not raise a sentinel, got %v", keys)
	}
}

// An entrypoint the allowlist has not learned about gets no wake either — but
// silently losing a feature is how a mechanism dies unnoticed, so it says so.
func TestWakeWaitWarnsOnAnUnknownSurface(t *testing.T) {
	p := sandbox(t)
	t.Setenv("CLAUDE_CODE_SESSION_ID", testSID)
	proj := initPeer(t, "bob")
	t.Chdir(proj)
	capture(t, "", func() int { return Send([]string{"-f", "alice", "bob", "hello"}) })

	t.Setenv("WHISPER_WAKE_TTL", "2")
	t.Setenv("CLAUDE_CODE_ENTRYPOINT", "some-future-surface")
	if _, code := captureStderr(t, func() int { return WakeWait([]string{"bob"}) }); code == 2 {
		t.Fatal("an unrecognised surface must not be woken")
	}
	if !fileExists(filepath.Join(p.Warnings(), "wake-unknown-surface-some-future-surface.warn")) {
		t.Fatal("refusing an unknown surface must be on the record")
	}

	// …and an operator who knows better can say so, which resolves the sentinel.
	t.Setenv("WHISPER_WAKE_SURFACES", "some-future-surface")
	if _, code := captureStderr(t, func() int { return WakeWait([]string{"bob"}) }); code != 2 {
		t.Error("WHISPER_WAKE_SURFACES must re-enable the surface")
	}
	if fileExists(filepath.Join(p.Warnings(), "wake-unknown-surface-some-future-surface.warn")) {
		t.Error("a resolved condition must clear its sentinel")
	}
}

// TestWakeIgnoresItsOwnMessage: a session alone on its peer sends to that peer;
// delivery will never hand the message back, so the watcher must not wake it.
func TestWakeIgnoresItsOwnMessage(t *testing.T) {
	p := sandbox(t)
	t.Setenv("CLAUDE_CODE_SESSION_ID", testSID)
	proj := initPeer(t, "bob")
	t.Chdir(proj)
	putMsg(t, p.Inbox("bob"), &msg.Message{
		ID: "msg-1753500004-e5e5", From: "bob", To: "bob", Content: "written by me",
		Priority: "normal", TTL: 3600, FromSessionID: testSID,
	})
	if _, code := armWatcher(t, "bob"); code != 0 {
		t.Errorf("its own message must not wake the session that wrote it (got %d)", code)
	}
}

// TestWakeWakesForAnIdPrefixAddress: '#' + the start of this session's id is an
// address delivery honours, so the watcher must wake for it too.
func TestWakeWakesForAnIdPrefixAddress(t *testing.T) {
	p := sandbox(t)
	t.Setenv("CLAUDE_CODE_SESSION_ID", testSID)
	proj := initPeer(t, "bob")
	t.Chdir(proj)
	putMsg(t, p.Inbox("bob"), &msg.Message{
		ID: "msg-1753500005-f6f6", From: "alice", To: "bob", Content: "by prefix",
		Priority: "normal", TTL: 3600, Session: "#aaaaaaaa",
	})
	if _, code := armWatcher(t, "bob"); code != 2 {
		t.Errorf("a '#' prefix of this session's id must wake it (got %d)", code)
	}
}

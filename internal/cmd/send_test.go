package cmd

import (
	"github.com/druide67/claude-whisper/internal/msg"
	"github.com/druide67/claude-whisper/internal/multi"
	"github.com/druide67/claude-whisper/internal/store"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// --- auto-reply targeting: a heartbeat is not a window -------------------------

// The blocker of the 27/07/2026 review, reproduced: bob's session "Ask" writes
// to alice, the human closes that window, and alice answers hours later. The
// heartbeat is still inside WHISPER_SESSION_GRACE (36 h), so the old guard
// declared the session live and stamped session_id on the reply — after which
// NO session could consume it: the survivor is refused by routeByID, nothing is
// rendered, and the content only resurfaces after WHISPER_ROUTE_TIMEOUT (8 h) as
// a metadata-only escalation banner. Auto-targeting is a default nobody asked
// for; it must never turn an immediate delivery into that.
func TestSendReplyRefusesToTargetAClosedWindow(t *testing.T) {
	p := sandbox(t)
	aliceProj := initPeer(t, "alice")
	bobProj := initPeer(t, "bob")
	// Only the survivor owns a process. sessBOB01 heartbeated moments ago and its
	// window is gone — the exact state 5 of the 14 peers of the measured bus were
	// in on 26/07/2026 (up to 28 h inside grace with no process).
	fakeRegistry(t, "sessBOB02")

	t.Chdir(bobProj)
	t.Setenv("CLAUDE_CODE_SESSION_ID", "sessBOB01")
	capture(t, ev("sessBOB01", "Ask"), func() int { return CheckInbox(nil) })
	sendCap(t, "-f", "bob", "alice", "what is the status?")
	capture(t, ev("sessBOB02", "Survivor"), func() int { return CheckInbox(nil) })
	parent := onlyMsg(t, p, "alice")

	t.Chdir(aliceProj)
	t.Setenv("CLAUDE_CODE_SESSION_ID", "sessALI01")
	errOut, code := sendCap(t, "-f", "alice", "-r", parent.ID, "bob", "status is green")

	if code != 0 {
		t.Fatalf("the reply must still be sent, got %d (%s)", code, errOut)
	}
	if m := onlyMsg(t, p, "bob"); m.SessionID != "" {
		t.Errorf("a session whose window is closed must not be targeted, got %q", m.SessionID)
	}
	if !strings.Contains(errOut, "no longer running") {
		t.Errorf("the downgrade to peer-level must be said out loud: %q", errOut)
	}

	// The point of the refusal: the answer is delivered on the very next prompt
	// of the surviving conversation, not eight hours later as metadata.
	t.Chdir(bobProj)
	out, _ := capture(t, ev("sessBOB02", "Survivor"), func() int { return CheckInbox(nil) })
	if !strings.Contains(out, "status is green") {
		t.Errorf("the reply must reach the session that is actually reading: %q", out)
	}
}

// The symmetric case: the asking window is still open, so the reply is aimed at
// it — this is the mis-routing fix the lot exists for (33 % of the verifiable
// deliveries reached the wrong session of the right peer, measured 26/07/2026).
func TestSendReplyTargetsASessionWhoseProcessIsAlive(t *testing.T) {
	p := sandbox(t)
	aliceProj := initPeer(t, "alice")
	bobProj := initPeer(t, "bob")
	fakeRegistry(t, "sessBOB01", "sessBOB02")

	t.Chdir(bobProj)
	t.Setenv("CLAUDE_CODE_SESSION_ID", "sessBOB01")
	capture(t, ev("sessBOB01", "Ask"), func() int { return CheckInbox(nil) })
	capture(t, ev("sessBOB02", "Other"), func() int { return CheckInbox(nil) })
	sendCap(t, "-f", "bob", "alice", "what is the status?")
	parent := onlyMsg(t, p, "alice")

	t.Chdir(aliceProj)
	t.Setenv("CLAUDE_CODE_SESSION_ID", "sessALI01")
	errOut, _ := sendCap(t, "-f", "alice", "-r", parent.ID, "bob", "status is green")

	if m := onlyMsg(t, p, "bob"); m.SessionID != "sessBOB01" {
		t.Errorf("a running asker must be answered directly, got %q", m.SessionID)
	}
	if !strings.Contains(errOut, "auto-addressed") {
		t.Errorf("auto-routing must be announced, not silent: %q", errOut)
	}
}

// An empty native registry means "cannot tell", never "nothing is running":
// on a surface that does not write <config>/sessions/, requiring proof of life
// would silently disable auto-routing everywhere. The heartbeat is then the
// best evidence available, and it is used — deliberately.
func TestSendReplyFallsBackToHeartbeatsWhenNothingCanBeProven(t *testing.T) {
	p := sandbox(t)
	aliceProj := initPeer(t, "alice")
	bobProj := initPeer(t, "bob")
	fakeRegistry(t) // registry present but blind: no session, no evidence

	t.Chdir(bobProj)
	t.Setenv("CLAUDE_CODE_SESSION_ID", "sessBOB01")
	capture(t, ev("sessBOB01", "Ask"), func() int { return CheckInbox(nil) })
	sendCap(t, "-f", "bob", "alice", "what is the status?")
	parent := onlyMsg(t, p, "alice")

	t.Chdir(aliceProj)
	t.Setenv("CLAUDE_CODE_SESSION_ID", "sessALI01")
	sendCap(t, "-f", "alice", "-r", parent.ID, "bob", "status is green")

	if m := onlyMsg(t, p, "bob"); m.SessionID != "sessBOB01" {
		t.Errorf("with no process evidence at all the heartbeat decides, got %q", m.SessionID)
	}
}

// --- send-time advisories: same evidence rule ---------------------------------

// One conversation open, one closed this morning: there is no ambiguity to warn
// about. Counting heartbeats made this fire on 5 of the 14 peers of the measured
// bus (26/07/2026), and a warning that cries wolf is a warning nobody reads —
// which leaves the addressing bug it was written to prevent unguarded.
func TestSendAmbiguityAdvisoryCountsOpenWindowsOnly(t *testing.T) {
	p := sandbox(t)
	initPeer(t, "alice")
	bobProj := initPeer(t, "bob")
	fakeRegistry(t, "sessBOB01")

	t.Chdir(bobProj)
	capture(t, ev("sessBOB01", "Refacto"), func() int { return CheckInbox(nil) })
	capture(t, ev("sessBOB02", "Closed this morning"), func() int { return CheckInbox(nil) })

	errOut, code := sendCap(t, "-f", "alice", "bob", "who reads this?")

	if code != 0 || countInbox(p, "bob") != 1 {
		t.Fatalf("the message must go out normally (code %d, %d pending)", code, countInbox(p, "bob"))
	}
	if strings.Contains(errOut, "live sessions") {
		t.Errorf("only one window can consume: no ambiguity to report, got %q", errOut)
	}
}

// The mirror image: a title carried only by a closed window is not addressable,
// and saying so at send time is the whole point of the advisory — the message
// would otherwise wait 8 h and then escalate to metadata only.
func TestSendWarnsWhenTheTargetTitleIsOnlyAClosedWindow(t *testing.T) {
	p := sandbox(t)
	initPeer(t, "alice")
	bobProj := initPeer(t, "bob")
	fakeRegistry(t, "sessBOB01")

	t.Chdir(bobProj)
	capture(t, ev("sessBOB01", "Refacto"), func() int { return CheckInbox(nil) })
	capture(t, ev("sessBOB02", "Closed this morning"), func() int { return CheckInbox(nil) })

	errOut, code := sendCap(t, "-f", "alice", "-s", "Closed this morning", "bob", "still there?")
	if !strings.Contains(errOut, "window is closed") {
		t.Errorf("a title whose window is closed must be flagged at send time: %q", errOut)
	}
	// A closed window is a real address, not a typo: the message is queued for it.
	if code != 0 || countInbox(p, "bob") != 1 {
		t.Errorf("a closed window must be queued, not refused: code=%d inbox=%d", code, countInbox(p, "bob"))
	}
	// …and an open one must stay quiet.
	errOut, _ = sendCap(t, "-f", "alice", "-s", "Refacto", "bob", "still there?")
	if strings.Contains(errOut, "no live session") {
		t.Errorf("an open window carrying the title must not be reported missing: %q", errOut)
	}
}

// --- the send gate ------------------------------------------------------------

// TestSendRefusesAnUnknownTitleOnlyWhenTheRegistryProvesCoverage: refusal only
// on POSITIVE proof (live sessions visible, none carries the target), -F sends
// anyway, and without proof the message goes with a warning.
func TestSendRefusesAnUnknownTitleOnlyWhenTheRegistryProvesCoverage(t *testing.T) {
	p := sandbox(t)
	initPeer(t, "alice")
	bobProj := initPeer(t, "bob")
	fakeRegistry(t, "sessBOB01", "anonBOB001")
	t.Chdir(bobProj)
	capture(t, ev("sessBOB01", "Refacto"), func() int { return CheckInbox(nil) })
	capture(t, ev("anonBOB001", ""), func() int { return CheckInbox(nil) })

	errOut, code := sendCap(t, "-f", "alice", "-s", "Nope", "bob", "anyone?")
	if code == 0 || countInbox(p, "bob") != 0 {
		t.Fatalf("a title nobody carries, while live sessions are proven, must be refused: code=%d inbox=%d", code, countInbox(p, "bob"))
	}
	for _, want := range []string{"refused", `"Refacto"`, "'#anonBOB0'", "-F queues"} {
		if !strings.Contains(errOut, want) {
			t.Errorf("the refusal must teach the valid addresses (%s missing): %q", want, errOut)
		}
	}
	if _, code := sendCap(t, "-f", "alice", "-s", "Nope", "-F", "bob", "anyone?"); code != 0 || countInbox(p, "bob") != 1 {
		t.Errorf("-F must send anyway: code=%d inbox=%d", code, countInbox(p, "bob"))
	}
	drainInbox(t, p, "bob")
	// A title that IS carried, and a prefix that IS carried: no gate at all.
	if errOut, code := sendCap(t, "-f", "alice", "-s", "Refacto", "bob", "hi"); code != 0 || strings.Contains(errOut, "no live session") {
		t.Errorf("a carried title passes silently: code=%d %q", code, errOut)
	}
	drainInbox(t, p, "bob")
	if errOut, code := sendCap(t, "-f", "alice", "-s", "#anonBOB0", "bob", "hi"); code != 0 || strings.Contains(errOut, "no live session") {
		t.Errorf("a carried prefix passes silently: code=%d %q", code, errOut)
	}
	if m := onlyMsgTitled(t, p, "bob", "#anonBOB0"); m == nil {
		t.Error("the prefix must travel in the session field, untouched")
	}
	// The registry cannot see any process of bob: warning, and the message goes.
	drainInbox(t, p, "bob")
	fakeRegistry(t) // a registry that knows nobody
	errOut, code = sendCap(t, "-f", "alice", "-s", "Nope", "bob", "anyone there, unproven?")
	if code != 0 || countInbox(p, "bob") != 1 || !strings.Contains(errOut, "no live session") {
		t.Errorf("without proof the old advisory applies and the message is queued: code=%d inbox=%d %q", code, countInbox(p, "bob"), errOut)
	}
}

// TestSendGateNamesTheSendersOwnTitle: a -s that is the SENDER's own title is a
// classic confusion; the refusal names it.
func TestSendGateNamesTheSendersOwnTitle(t *testing.T) {
	p := sandbox(t)
	aliceProj := initPeer(t, "alice")
	initPeer(t, "bob")
	fakeRegistry(t, "sessBOB01", "sessALICE1")
	heartbeat(t, p, "bob", "sessBOB01", "Refacto")
	heartbeat(t, p, "alice", "sessALICE1", "My-Own-Title")
	t.Chdir(aliceProj)
	t.Setenv("CLAUDE_CODE_SESSION_ID", "sessALICE1")

	errOut, code := sendCap(t, "-s", "My-Own-Title", "bob", "oops")
	if code == 0 || !strings.Contains(errOut, "YOUR OWN session") {
		t.Errorf("the refusal must name the confusion: code=%d %q", code, errOut)
	}
}

func onlyMsgTitled(t *testing.T, p store.Paths, peer, session string) *msg.Message {
	t.Helper()
	m := onlyMsg(t, p, peer)
	if m == nil || m.Session != session {
		return nil
	}
	return m
}

// TestSendBetweenSessionsOfOnePeer: a session writing to a sibling of its own
// peer may address a closed sibling, may not address itself, and is told when
// nobody else is there to read.
func TestSendBetweenSessionsOfOnePeer(t *testing.T) {
	p := sandbox(t)
	bobProj := initPeer(t, "bob")
	fakeRegistry(t, "sessBOBDEV1") // only the sender's window is open
	heartbeat(t, p, "bob", "sessBOBDEV1", "Dev")
	heartbeat(t, p, "bob", "sessBOBSEO1", "SEO") // closed sibling
	t.Chdir(bobProj)
	t.Setenv("CLAUDE_CODE_SESSION_ID", "sessBOBDEV1")

	errOut, code := sendCap(t, "-s", "Dev", "bob", "to myself")
	if code == 0 || !strings.Contains(errOut, "YOUR OWN session") || countInbox(p, "bob") != 0 {
		t.Errorf("addressing one's own session is refused: code=%d %q", code, errOut)
	}
	errOut, code = sendCap(t, "-s", "SEO", "bob", "for the closed sibling")
	if code != 0 || !strings.Contains(errOut, "window is closed") || !strings.Contains(errOut, "never back to you") {
		t.Errorf("a closed sibling is a valid address, queued with its fate named: code=%d %q", code, errOut)
	}
	errOut, code = sendCap(t, "bob", "for whoever comes next")
	if code != 0 || !strings.Contains(errOut, "no other session of \"bob\" is running") {
		t.Errorf("the sender must learn that nobody else is there to read: code=%d %q", code, errOut)
	}
	if strings.Contains(errOut, "live sessions and this message targets none") {
		t.Errorf("the sender itself is not a candidate reader, so there is no ambiguity: %q", errOut)
	}
}

// --- the two ledgers ----------------------------------------------------------

// A send the circuit breaker refuses never reaches an inbox, so it must leave no
// trace in the dedup ledger. Until the review of 27/07/2026 it did: the operator
// who raised the limit and re-sent the identical text inside the 30 s window was
// told "identical message already sent […] nothing was queued" about a message
// that had never been sent, with a sentinel asserting the same falsehood.
func TestSendRefusedByTheBreakerLeavesNoDedupEntry(t *testing.T) {
	p := sandbox(t)
	initPeer(t, "alice")
	initPeer(t, "bob")
	t.Setenv("WHISPER_PAIR_HARD", "1")

	if _, code := sendCap(t, "-f", "alice", "bob", "filler"); code != 0 {
		t.Fatalf("the first send must fill the pair window, got %d", code)
	}
	errOut, code := sendCap(t, "-f", "alice", "bob", "important never sent")
	if code == 0 {
		t.Fatal("the breaker must refuse the second send")
	}
	if !strings.Contains(errOut, "REFUSED") {
		t.Errorf("the breaker refusal must be explicit: %q", errOut)
	}
	if n := countInbox(p, "bob"); n != 1 {
		t.Fatalf("nothing was queued by the refused send, got %d pending", n)
	}

	// The operator raises the limit and re-sends the very same text, at once.
	t.Setenv("WHISPER_PAIR_HARD", "20")
	errOut, code = sendCap(t, "-f", "alice", "bob", "important never sent")
	if code != 0 {
		t.Fatalf("a message that was never queued cannot be its own duplicate: exit %d (%s)", code, errOut)
	}
	if n := countInbox(p, "bob"); n != 2 {
		t.Errorf("the retry must be queued, got %d pending", n)
	}
	if fileExists(filepath.Join(p.Warnings(), "send-duplicate-alice-bob.warn")) {
		t.Error("no duplicate happened: no sentinel may claim one")
	}
}

// The ledger records what actually reached an inbox — nothing else. A write that
// fails must not lock the retry out of the dedup window either.
func TestDedupLedgerOnlyRemembersMessagesThatWereQueued(t *testing.T) {
	p := sandbox(t)
	initPeer(t, "alice")
	initPeer(t, "bob")
	t.Setenv("WHISPER_PAIR_HARD", "1")

	sendCap(t, "-f", "alice", "bob", "filler")
	sendCap(t, "-f", "alice", "bob", "refused by the breaker")

	b, err := os.ReadFile(p.RecentSends())
	if err != nil {
		t.Fatalf("the ledger must exist after an accepted send: %v", err)
	}
	if n := strings.Count(string(b), `"key"`); n != 1 {
		t.Errorf("only the accepted send belongs in the ledger, found %d entries: %s", n, b)
	}
}

// TestSendRecordsWhoCarriesTheThread: a session writing in a thread becomes its
// carrier for its own peer, and a reply inherits its parent's thread.
func TestSendRecordsWhoCarriesTheThread(t *testing.T) {
	p := sandbox(t)
	initPeer(t, "alice")
	bobProj := initPeer(t, "bob")
	heartbeat(t, p, "bob", "sessBOBTH1", "Dev")
	t.Chdir(bobProj)
	t.Setenv("CLAUDE_CODE_SESSION_ID", "sessBOBTH1")
	if _, code := sendCap(t, "-t", "salles", "alice", "question"); code != 0 {
		t.Fatal("send failed")
	}
	if o := multi.Load(p.MultiState("bob")).Threads["salles"]; o == nil || o.SID != "sessBOBTH1" {
		t.Fatalf("the sending session must carry the thread: %+v", o)
	}
	parent := onlyMsg(t, p, "alice")
	t.Setenv("CLAUDE_CODE_SESSION_ID", "")
	if errOut, code := sendCap(t, "-f", "alice", "-r", parent.ID, "bob", "reply"); code != 0 {
		t.Fatalf("reply failed: %s", errOut)
	}
	if m := onlyMsg(t, p, "bob"); m == nil || m.Thread != "salles" {
		t.Errorf("a reply stays in its parent's thread: %+v", m)
	}
}

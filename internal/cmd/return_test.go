package cmd

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/druide67/claude-whisper/internal/msg"
)

// twoSessionPeer registers two conversations of `bob` (an empty-inbox prompt is
// what puts a session in the registry) and returns bob's project dir.
func twoSessionPeer(t *testing.T, proj string) {
	t.Helper()
	t.Chdir(proj)
	capture(t, ev("sessAAA00001", ""), func() int { return CheckInbox(nil) })
	capture(t, ev("sessBBB00001", ""), func() int { return CheckInbox(nil) })
}

// returnAs runs `whisper return` as one session (the identity comes from the
// environment, exactly as it does inside a Claude Code conversation).
func returnAs(t *testing.T, sid string, args ...string) (string, int) {
	t.Helper()
	t.Setenv("CLAUDE_CODE_SESSION_ID", sid)
	var code int
	out, _ := capture(t, "", func() int { code = Return(args); return code })
	return out, code
}

// TestReturnExcludesTheReturner is the rule the peer who lived the 26/07/2026
// mis-delivery insisted on: putting a handed-back message in front of everybody
// again means the most active session takes it right back at its next prompt,
// in a loop, while the conversation it was written for never sees it.
func TestReturnExcludesTheReturner(t *testing.T) {
	p := sandbox(t)
	initPeer(t, "alice")
	bobProj := initPeer(t, "bob")
	twoSessionPeer(t, bobProj)

	capture(t, "", func() int { return Send([]string{"-f", "alice", "bob", "answer-about-billing"}) })
	id := onlyMsg(t, p, "bob").ID

	out, _ := capture(t, ev("sessAAA00001", ""), func() int { return CheckInbox(nil) })
	if !strings.Contains(out, "answer-about-billing") {
		t.Fatalf("the first session to prompt consumes a peer-level message: %q", out)
	}
	if _, code := returnAs(t, "sessAAA00001", id, "this answers a question I never asked"); code != 0 {
		t.Fatalf("return failed (code %d)", code)
	}
	if countInbox(p, "bob") != 1 {
		t.Fatal("a returned message goes back to the inbox, it is not dropped")
	}

	out, _ = capture(t, ev("sessAAA00001", ""), func() int { return CheckInbox(nil) })
	if strings.Contains(out, "answer-about-billing") {
		t.Errorf("the session that handed it back must never be offered it again: %q", out)
	}
	out, _ = capture(t, ev("sessBBB00001", ""), func() int { return CheckInbox(nil) })
	if !strings.Contains(out, "answer-about-billing") {
		t.Errorf("the sibling must get it: %q", out)
	}
	if countInbox(p, "bob") != 0 {
		t.Error("the sibling's delivery consumes it, like any other")
	}
}

// TestReturnEveryoneRaisesItToAHuman: a message every conversation has handed
// back is a message for nobody. Circling forever is the failure this mechanism
// exists to end, so it stops and a sentinel says so.
func TestReturnEveryoneRaisesItToAHuman(t *testing.T) {
	p := sandbox(t)
	initPeer(t, "alice")
	bobProj := initPeer(t, "bob")
	twoSessionPeer(t, bobProj)

	capture(t, "", func() int { return Send([]string{"-f", "alice", "bob", "orphan-order"}) })
	id := onlyMsg(t, p, "bob").ID

	capture(t, ev("sessAAA00001", ""), func() int { return CheckInbox(nil) })
	returnAs(t, "sessAAA00001", id, "not mine")
	capture(t, ev("sessBBB00001", ""), func() int { return CheckInbox(nil) })
	out, code := returnAs(t, "sessBBB00001", id, "not mine either")
	if code != 0 {
		t.Fatalf("return failed (code %d)", code)
	}
	if !strings.Contains(out, "flagged for a human") {
		t.Errorf("the last returner must be told it is now nobody's: %q", out)
	}
	warns, _ := filepath.Glob(filepath.Join(p.Warnings(), "returned-unclaimed-*.warn"))
	if len(warns) != 1 {
		t.Fatalf("expected one returned-unclaimed sentinel, found %d", len(warns))
	}
	b, _ := os.ReadFile(warns[0])
	if !strings.Contains(string(b), id) {
		t.Errorf("the sentinel must name the message: %s", b)
	}

	// It stays pending and invisible to both — never consumed toward nobody.
	for _, sid := range []string{"sessAAA00001", "sessBBB00001"} {
		out, _ := capture(t, ev(sid, ""), func() int { return CheckInbox(nil) })
		if strings.Contains(out, "orphan-order") {
			t.Errorf("%s returned it and must not see it again: %q", sid, out)
		}
	}
	if countInbox(p, "bob") != 1 {
		t.Fatal("a message nobody claims stays pending, for a human to arbitrate")
	}

	// A conversation that never saw it can still take it — and that resolves
	// the sentinel, which must not outlive its condition.
	out, _ = capture(t, ev("sessCCC00001", ""), func() int { return CheckInbox(nil) })
	if !strings.Contains(out, "orphan-order") {
		t.Errorf("a new conversation is a new candidate: %q", out)
	}
	warns, _ = filepath.Glob(filepath.Join(p.Warnings(), "returned-unclaimed-*.warn"))
	if len(warns) != 0 {
		t.Errorf("a delivered message must clear its sentinel, found %v", warns)
	}
}

// TestReturnIsIdempotent: a session that runs it twice (a retried tool call, a
// resumed turn) must not grow the list nor fail.
func TestReturnIsIdempotent(t *testing.T) {
	p := sandbox(t)
	initPeer(t, "alice")
	bobProj := initPeer(t, "bob")
	twoSessionPeer(t, bobProj)
	capture(t, "", func() int { return Send([]string{"-f", "alice", "bob", "twice"}) })
	id := onlyMsg(t, p, "bob").ID
	capture(t, ev("sessAAA00001", ""), func() int { return CheckInbox(nil) })

	returnAs(t, "sessAAA00001", id)
	if _, code := returnAs(t, "sessAAA00001", id); code != 0 {
		t.Fatalf("a second return must be a no-op, got code %d", code)
	}
	m := onlyMsg(t, p, "bob")
	if len(m.ReturnedBy) != 1 || m.ReturnedBy[0] != "sessAAA00001" {
		t.Errorf("returned_by must hold each session once: %v", m.ReturnedBy)
	}
}

// TestReturnRefusesWithoutAProvableIdentity: without a session id there is
// nobody to exclude, so the message would be handed straight back to the
// session that returned it — the loop this command exists to break. Refuse
// loudly instead, and leave the message exactly where it is.
func TestReturnRefusesWithoutAProvableIdentity(t *testing.T) {
	p := sandbox(t)
	initPeer(t, "alice")
	bobProj := initPeer(t, "bob")
	t.Chdir(bobProj)
	capture(t, "", func() int { return Send([]string{"-f", "alice", "bob", "needs-identity"}) })
	id := onlyMsg(t, p, "bob").ID
	capture(t, ev("sessAAA00001", ""), func() int { return CheckInbox(nil) })

	if _, code := returnAs(t, "", id); code == 0 {
		t.Fatal("a return with no provable session identity must be refused")
	}
	if countInbox(p, "bob") != 0 {
		t.Error("a refused return must change nothing")
	}
	if !fileExists(filepath.Join(p.Archive(), id+".json")) {
		t.Error("the message must stay archived where the delivery left it")
	}
}

// TestReturnRefusesForeignAndUnknownMessages: archive/ is GLOBAL, so a lookup by
// id alone would let one peer resurrect another peer's mail into its own inbox —
// the very leak between peers the 26/07 lot closed on the delivery side.
func TestReturnRefusesForeignAndUnknownMessages(t *testing.T) {
	p := sandbox(t)
	aliceProj := initPeer(t, "alice")
	bobProj := initPeer(t, "bob")

	// alice receives and consumes a message: it now sits in the shared archive.
	t.Chdir(aliceProj)
	capture(t, "", func() int { return Send([]string{"-f", "bob", "alice", "for-alice-only"}) })
	id := onlyMsg(t, p, "alice").ID
	capture(t, ev("sessALI00001", ""), func() int { return CheckInbox(nil) })

	t.Chdir(bobProj)
	if _, code := returnAs(t, "sessAAA00001", id); code == 0 {
		t.Error("bob must not be able to hand back a message addressed to alice")
	}
	if countInbox(p, "bob") != 0 {
		t.Fatal("a foreign message must never land in this peer's inbox")
	}
	if _, code := returnAs(t, "sessAAA00001", "msg-1000-ffff"); code == 0 {
		t.Error("an unknown id must be refused")
	}
	if _, code := returnAs(t, "sessAAA00001", "not-an-id"); code == 0 {
		t.Error("a malformed id must be refused")
	}
}

// TestReturnRefusesABroadcast: '*' is addressed to every session, so there is
// nobody to hand it back to — and excluding a session from it would strand the
// message, since archival waits for every live session to have seen it.
func TestReturnRefusesABroadcast(t *testing.T) {
	p := sandbox(t)
	initPeer(t, "alice")
	bobProj := initPeer(t, "bob")
	twoSessionPeer(t, bobProj)
	capture(t, "", func() int { return Send([]string{"-f", "alice", "-s", "*", "bob", "for-everyone"}) })
	id := onlyMsg(t, p, "bob").ID
	capture(t, ev("sessAAA00001", ""), func() int { return CheckInbox(nil) })

	if _, code := returnAs(t, "sessAAA00001", id); code == 0 {
		t.Fatal("a broadcast must not be returnable")
	}
	m := onlyMsg(t, p, "bob")
	if len(m.ReturnedBy) != 0 {
		t.Errorf("a refused return must not mark the message: %v", m.ReturnedBy)
	}
}

// TestHandBackHintOnlyWhenSomeoneElseCouldTakeIt: the instruction block is paid
// for at every delivery, so the escape hatch is only advertised where it means
// something — a project running a single conversation has nobody to hand a
// message back to.
func TestHandBackHintOnlyWhenSomeoneElseCouldTakeIt(t *testing.T) {
	sandbox(t)
	initPeer(t, "alice")
	bobProj := initPeer(t, "bob")
	t.Chdir(bobProj)

	capture(t, "", func() int { return Send([]string{"-f", "alice", "bob", "solo"}) })
	out, _ := capture(t, ev("sessAAA00001", ""), func() int { return CheckInbox(nil) })
	if strings.Contains(out, "whisper return") {
		t.Errorf("a single conversation must not be told to hand messages back: %q", out)
	}

	capture(t, ev("sessBBB00001", ""), func() int { return CheckInbox(nil) }) // second session appears
	capture(t, "", func() int { return Send([]string{"-f", "alice", "bob", "duo"}) })
	out, _ = capture(t, ev("sessAAA00001", ""), func() int { return CheckInbox(nil) })
	if !strings.Contains(out, "whisper return") {
		t.Errorf("with siblings, the reader must know it can hand a message back: %q", out)
	}
}

// TestReturnedMessageKeepsItsAddress: handing back is bookkeeping on the
// envelope, never a rewrite of the mail. Everything else — content, sender,
// target, thread — must survive untouched, and the file must stay parseable by
// every other reader of the bus.
func TestReturnedMessageKeepsItsAddress(t *testing.T) {
	p := sandbox(t)
	initPeer(t, "alice")
	bobProj := initPeer(t, "bob")
	twoSessionPeer(t, bobProj)
	f := putMsg(t, p.Inbox("bob"), &msg.Message{
		ID: "msg-1000-ab01", From: "alice", To: "bob", Content: "payload",
		Thread: "billing", InReplyTo: "msg-999-aaaa", FromSessionID: "sessALICE1",
		FromSession: "Ops", Priority: "urgent", HopCount: 3,
	})
	capture(t, ev("sessAAA00001", ""), func() int { return CheckInbox(nil) })
	if _, code := returnAs(t, "sessAAA00001", "msg-1000-ab01"); code != 0 {
		t.Fatalf("return failed (code %d)", code)
	}
	m := onlyMsg(t, p, "bob")
	if m.Content != "payload" || m.Thread != "billing" || m.InReplyTo != "msg-999-aaaa" ||
		m.FromSessionID != "sessALICE1" || m.FromSession != "Ops" || m.Priority != "urgent" || m.HopCount != 3 {
		t.Errorf("a returned message must keep every other field: %+v", m)
	}
	if fileExists(filepath.Join(p.Archive(), "msg-1000-ab01.json")) {
		t.Error("a returned message must not be left in the archive as well (double delivery)")
	}
	_ = f
}

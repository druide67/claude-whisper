package cmd

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/druide67/claude-whisper/internal/msg"
)

// The `whisper return` verb was withdrawn by the 27/07/2026 review (see
// msg.Message.ReturnedBy). These two tests guard what the withdrawal buys: the
// only field it left behind can neither arrive from the network nor suppress a
// delivery. They live here rather than next to the other spool tests so that
// the file that carried the verb now carries the proof it is gone.

// TestDepositRefusesReturnedBy: session ids travel in clear (from_session_id,
// the rendered banners), so a registered remote peer knows how to name a local
// conversation. If a deposited returned_by were honoured anywhere downstream,
// that peer could pick which conversation never sees its own message. No sender
// has any reason to write the field, so the deposit refuses it outright instead
// of validating a shape.
func TestDepositRefusesReturnedBy(t *testing.T) {
	p := sandbox(t)
	initPeer(t, "bob")
	initPeer(t, "remote-agent")

	_, code := spoolDep(t, "remote-agent",
		`{"id":"msg-1-aa","from":"remote-agent","to":"bob","content":"x","returned_by":["sessBOB01"]}`)
	if code != 1 {
		t.Errorf("a deposit carrying returned_by must be refused, got exit %d", code)
	}
	if countInbox(p, "bob") != 0 {
		t.Error("a refused deposit must write nothing")
	}

	// The same message without the field is ordinary mail.
	if _, code := spoolDep(t, "remote-agent",
		`{"id":"msg-1-aa","from":"remote-agent","to":"bob","content":"x"}`); code != 0 {
		t.Fatalf("a deposit without returned_by must be accepted, got exit %d", code)
	}
}

// TestReturnedByNeverSuppressesADelivery: with the verb gone, the field can only
// come from a hand edit or from a message written by the short-lived version
// that had it. Either way delivery is decided by the address alone — a session
// named in returned_by still receives its mail, and no sentinel is raised in its
// name.
func TestReturnedByNeverSuppressesADelivery(t *testing.T) {
	p := sandbox(t)
	initPeer(t, "alice")
	bobProj := initPeer(t, "bob")
	t.Chdir(bobProj)

	putMsg(t, p.Inbox("bob"), &msg.Message{
		ID: "msg-1000-ab01", From: "alice", To: "bob", Content: "status is green",
		ReturnedBy: []string{"sessAAA00001"},
	})
	out, _ := capture(t, ev("sessAAA00001", ""), func() int { return CheckInbox(nil) })
	if !strings.Contains(out, "status is green") {
		t.Errorf("returned_by must not withhold a message from the session it names: %q", out)
	}
	if countInbox(p, "bob") != 0 {
		t.Error("the delivery must consume the message like any other")
	}
	warns, _ := filepath.Glob(filepath.Join(p.Warnings(), "returned-unclaimed-*.warn"))
	if len(warns) != 0 {
		t.Errorf("no sentinel may survive the withdrawn verb, found %v", warns)
	}
}

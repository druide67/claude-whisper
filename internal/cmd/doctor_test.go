package cmd

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/druide67/claude-whisper/internal/msg"
	"github.com/druide67/claude-whisper/internal/warn"
)

// TestASentinelWithoutItsFileBecomesVanished: an unrouted-pending sentinel whose
// message is in no inbox, claim or archive is relabeled vanished by doctor —
// nothing here removes a message without archiving it — and never removed.
func TestASentinelWithoutItsFileBecomesVanished(t *testing.T) {
	p := sandbox(t)
	initPeer(t, "bob")
	_ = warn.Write(p, "unrouted-pending", "msg-1000-gone1", map[string]any{
		"msg_id": "msg-1000-gone1", "from": "alice", "target_session": "some-peer",
	})
	// A pending message with a sentinel keeps its sentinel.
	putMsg(t, p.Inbox("bob"), &msg.Message{ID: "msg-1000-here1", From: "alice", To: "bob", Content: "x", Session: "Ghost"})
	_ = warn.Write(p, "unrouted-pending", "msg-1000-here1", map[string]any{"msg_id": "msg-1000-here1"})

	out, _ := capture(t, "", func() int { return Doctor(nil) })
	if !strings.Contains(out, "vanished") {
		t.Fatalf("doctor must report the vanished message: %s", out)
	}
	if !fileExists(filepath.Join(p.Warnings(), "vanished-msg-1000-gone1.warn")) {
		t.Fatal("the sentinel must be relabeled vanished-<id>.warn")
	}
	if fileExists(filepath.Join(p.Warnings(), "unrouted-pending-msg-1000-gone1.warn")) {
		t.Error("the unrouted-pending label was a lie about a file that no longer exists")
	}
	if !fileExists(filepath.Join(p.Warnings(), "unrouted-pending-msg-1000-here1.warn")) {
		t.Error("a message still on disk keeps its pending sentinel")
	}
	b, _ := os.ReadFile(filepath.Join(p.Warnings(), "vanished-msg-1000-gone1.warn"))
	for _, want := range []string{`"from":"alice"`, `"target_session":"some-peer"`, "last_seen"} {
		if !strings.Contains(string(b), want) {
			t.Errorf("the evidence must carry %s: %s", want, b)
		}
	}
	// Never cleared automatically — not by a second run, not by --fix.
	capture(t, "", func() int { return Doctor(nil) })
	capture(t, "", func() int { return Doctor([]string{"--fix", "--yes"}) })
	if !fileExists(filepath.Join(p.Warnings(), "vanished-msg-1000-gone1.warn")) {
		t.Error("vanished is evidence: only a human removes it")
	}
}

package cmd

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/druide67/claude-whisper/internal/multi"
)

// drifted runs the hooks of a session started in alice's project while its
// shell sits in dir, the way Claude Code runs them.
func drifted(t *testing.T, aliceDir, dir string) {
	t.Helper()
	t.Setenv("CLAUDE_PROJECT_DIR", aliceDir)
	t.Setenv("CLAUDE_CODE_SESSION_ID", testSID)
	t.Setenv("WHISPER_WAKE_TTL", "2")
	t.Setenv("WHISPER_WAKE_POLL_MS", "50")
	t.Chdir(dir)
}

const driftPrompt = `{"hook_event_name":"UserPromptSubmit","session_id":"` + testSID + `"}`

func TestHooksFollowTheProjectNotTheShell(t *testing.T) {
	for _, where := range []string{"a folder without a peer", "another peer's folder"} {
		t.Run(where, func(t *testing.T) {
			p := sandbox(t)
			fakeRegistry(t, testSID)
			aliceDir, dir := initPeer(t, "alice"), t.TempDir()
			bobDir := initPeer(t, "bob")
			if strings.HasPrefix(where, "another") {
				dir = bobDir
			}
			capture(t, "", func() int { return Send([]string{"-f", "carol", "alice", "for alice"}) })
			capture(t, "", func() int { return Send([]string{"-f", "carol", "bob", "for bob"}) })
			drifted(t, aliceDir, dir)

			if out, code := captureStderr(t, func() int { return WakeWait(nil) }); code != 2 {
				t.Fatalf("the watcher did not wake its session (exit %d): %s", code, out)
			}
			out, _ := capture(t, driftPrompt, func() int { return CheckInbox(nil) })
			if !strings.Contains(out, "for alice") || strings.Contains(out, "for bob") {
				t.Fatalf("a session of alice must read alice's mail and only that:\n%s", out)
			}
			if multi.Load(p.MultiState("bob")).Sessions[testSID] != nil {
				t.Error("the session was recorded as one of bob's")
			}
		})
	}
}

// A session started outside any peer's project stays outside when it visits one.
func TestHooksOfAnUnenrolledProjectReadNobodysMail(t *testing.T) {
	sandbox(t)
	fakeRegistry(t, testSID)
	bobDir := initPeer(t, "bob")
	capture(t, "", func() int { return Send([]string{"-f", "carol", "bob", "for bob"}) })
	drifted(t, t.TempDir(), bobDir)

	if _, code := captureStderr(t, func() int { return WakeWait(nil) }); code != 0 {
		t.Errorf("a visitor was woken for bob's mail (exit %d)", code)
	}
	if out, _ := capture(t, driftPrompt, func() int { return CheckInbox(nil) }); out != "" {
		t.Errorf("a visitor read bob's mail:\n%s", out)
	}
}

// `holder me` moves the mail of the session's own peer, wherever its shell is.
func TestHolderActsOnTheSessionsPeer(t *testing.T) {
	p := sandbox(t)
	aliceDir, bobDir := initPeer(t, "alice"), initPeer(t, "bob")
	drifted(t, aliceDir, aliceDir)
	capture(t, driftPrompt, func() int { return CheckInbox(nil) })
	t.Chdir(bobDir)
	capture(t, "", func() int { return Holder([]string{"me"}) })
	if multi.Load(p.MultiState("alice")).HolderSID != testSID {
		t.Error("alice's mailbox was not moved to her session")
	}
	if _, err := os.Stat(filepath.Clean(p.MultiState("bob"))); err == nil && multi.Load(p.MultiState("bob")).HolderSID != "" {
		t.Error("bob's mailbox was moved")
	}
}

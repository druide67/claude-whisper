package cmd

import (
	"os"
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
	t.Setenv("CLAUDE_CODE_ENTRYPOINT", "cli")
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
			if log, _ := os.ReadFile(wakeLogPath(p)); !strings.Contains(string(log), `"peer":"alice"`) || strings.Contains(string(log), `"peer":"bob"`) {
				t.Fatalf("woken for the wrong mailbox: %s", log)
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
	if multi.Load(p.MultiState("bob")).HolderSID != "" {
		t.Error("bob's mailbox was moved")
	}
	// A title names a session of ONE peer: which one must be said.
	if _, code := capture(t, "", func() int { return Holder([]string{"BobMain"}) }); code == 0 {
		t.Error("a title was accepted although the session and the directory name two peers")
	}
	if _, code := capture(t, "", func() int { return Holder([]string{"--peer", "bob", "BobMain"}) }); code != 0 || multi.Load(p.MultiState("bob")).HolderTitle != "BobMain" {
		t.Error("--peer bob must designate bob's holder")
	}
}

// A session that will never read bob's mail may sign bob, but must say so and
// must not have the reply addressed to itself.
func TestOutsiderSignsWithoutClaimingTheReply(t *testing.T) {
	p := sandbox(t)
	bobDir := initPeer(t, "bob")
	initPeer(t, "carol")
	drifted(t, t.TempDir(), bobDir)
	for _, send := range []func() int{
		func() int { return Send([]string{"carol", "question"}) },
		func() int { return Broadcast([]string{"question to all"}) },
	} {
		out, code := capture(t, "", send)
		if code != 0 || !strings.Contains(out, "not here") {
			t.Errorf("exit %d, the sender was not told where replies go:\n%s", code, out)
		}
	}
	files := collectMessages(p, "carol")
	if len(files) != 2 {
		t.Fatalf("%d messages, want 2", len(files))
	}
	for _, f := range files {
		if m, ok := peekMsg(f); !ok || m.From != "bob" || m.FromSessionID != "" {
			t.Errorf("signed %q by session %q, want bob and no session", m.From, m.FromSessionID)
		}
	}
}

// A session wrongly recorded by another peer stops holding that peer's mail at
// its next prompt at home.
func TestPromptAtHomeLeavesOtherRegistries(t *testing.T) {
	p := sandbox(t)
	aliceDir := initPeer(t, "alice")
	initPeer(t, "bob")
	st := multi.Load(p.MultiState("bob"))
	st.Heartbeat(testSID, "Ghost", 1000)
	st.Heartbeat("sessBOB001", "BobMain", 2000)
	st.OwnThread("t1", testSID, 1000)
	st.OwnThread("t2", "sessBOB001", 2000)
	st.MarkSeen("msg-1", testSID)
	st.HolderTitle = "Ghost"
	if err := multi.Save(p.MultiState("bob"), st); err != nil {
		t.Fatal(err)
	}
	drifted(t, aliceDir, aliceDir)
	capture(t, driftPrompt, func() int { return CheckInbox(nil) })

	st = multi.Load(p.MultiState("bob"))
	if st.Sessions[testSID] != nil || st.HolderTitle != "" || st.Threads["t1"] != nil || st.HasSeen("msg-1", testSID) || st.Names["Ghost"] != nil {
		t.Errorf("traces of the session remain in bob's registry: %+v", st)
	}
	if st.Sessions["sessBOB001"] == nil || st.Threads["t2"] == nil {
		t.Error("bob's own session was touched")
	}
	if multi.Load(p.MultiState("alice")).Sessions[testSID] == nil {
		t.Error("the session is missing from its own registry")
	}
}

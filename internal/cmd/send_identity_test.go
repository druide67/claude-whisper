package cmd

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/druide67/claude-whisper/internal/msg"
	"github.com/druide67/claude-whisper/internal/multi"
	"github.com/druide67/claude-whisper/internal/store"
)

// fromOf returns who signed the message carrying `content` in peer's inbox.
// Looked up by content: file names of one second sort by a random suffix.
func fromOf(t *testing.T, p store.Paths, peer, content string) string {
	t.Helper()
	entries, _ := os.ReadDir(p.Inbox(peer))
	for _, e := range entries {
		if !isMsg(e.Name()) {
			continue
		}
		b, _ := os.ReadFile(filepath.Join(p.Inbox(peer), e.Name()))
		m, err := msg.Parse(b)
		if err == nil && m.Content == content {
			return m.From
		}
	}
	return ""
}

// A session signs with the peer it belongs to, wherever its shell has wandered.
func TestSendSignsWithTheSessionsPeerNotTheDirectorys(t *testing.T) {
	p := sandbox(t)
	initPeer(t, "alice")
	bobDir := initPeer(t, "bob")
	initPeer(t, "carol")
	st := multi.Load(p.MultiState("alice"))
	st.Heartbeat("sessALICE1", "", 1000)
	if err := multi.Save(p.MultiState("alice"), st); err != nil {
		t.Fatal(err)
	}
	t.Chdir(bobDir)

	t.Setenv("CLAUDE_CODE_SESSION_ID", "sessALICE1")
	out, code := capture(t, "", func() int { return Send([]string{"carol", "from another peer's folder"}) })
	if got := fromOf(t, p, "carol", "from another peer's folder"); code != 0 || got != "alice" {
		t.Fatalf("exit %d, signed %q, want alice\n%s", code, got, out)
	}
	if !strings.Contains(out, "signed alice") || !strings.Contains(out, "not bob") {
		t.Errorf("the override is not announced:\n%s", out)
	}

	// An explicit --from still wins, and a session no registry knows falls back to the directory.
	capture(t, "", func() int { return Send([]string{"-f", "bob", "carol", "explicit from"}) })
	if got := fromOf(t, p, "carol", "explicit from"); got != "bob" {
		t.Errorf("-f bob signed %q", got)
	}
	t.Setenv("CLAUDE_CODE_SESSION_ID", "sessNOBODY")
	capture(t, "", func() int { return Send([]string{"carol", "unknown session"}) })
	if got := fromOf(t, p, "carol", "unknown session"); got != "bob" {
		t.Errorf("an unknown session signed %q, want the directory's peer", got)
	}
	t.Setenv("CLAUDE_CODE_SESSION_ID", "")
	capture(t, "", func() int { return Send([]string{"carol", "no session at all"}) })
	if got := fromOf(t, p, "carol", "no session at all"); got != "bob" {
		t.Errorf("outside a session signed %q, want the directory's peer", got)
	}
}

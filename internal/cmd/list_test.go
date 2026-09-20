package cmd

import (
	"strings"
	"testing"
)

// lineWith returns the single output line containing needle (fatal otherwise) —
// asserting on a whole multi-peer listing hides which line actually matched.
func lineWith(t *testing.T, out, needle string) string {
	t.Helper()
	var hit []string
	for _, l := range strings.Split(out, "\n") {
		if strings.Contains(l, needle) {
			hit = append(hit, l)
		}
	}
	if len(hit) != 1 {
		t.Fatalf("want exactly one line containing %q, got %d in:\n%s", needle, len(hit), out)
	}
	return hit[0]
}

// `whisper list --sessions` is the command an operator reads BEFORE choosing a
// -s, and it used to answer on the heartbeat alone (36 h) while `send` already
// demanded a live process: a window closed three hours ago was offered as a
// target, and the send that followed refused it. Two opposite answers from one
// binary, ten seconds apart, the wrong one coming from the discovery side.
//
// A closed window is marked, not hidden: a session that disappears from the
// listing is a support call, one that carries its state is an answer.
func TestListSessionsMarksAClosedWindow(t *testing.T) {
	p := sandbox(t)
	initPeer(t, "bob")
	fakeRegistry(t, "sessOPEN001", "anonOPEN01") // the sessions that own a process
	heartbeat(t, p, "bob", "sessOPEN001", "Open")
	heartbeat(t, p, "bob", "anonOPEN01", "")     // running, untitled: reachable by id prefix
	heartbeat(t, p, "bob", "sessSHUT001", "Ops") // fresh heartbeat, window closed
	heartbeat(t, p, "bob", "sessANON001", "")    // idem, and untitled

	out, code := capture(t, "", func() int { return List([]string{"--sessions"}) })
	if code != 0 {
		t.Fatalf("list exited %d: %s", code, out)
	}
	if l := lineWith(t, out, `"Ops"`); !strings.Contains(l, "CLOSED") {
		t.Errorf("a title carried only by a closed window must be marked, got %q", l)
	}
	if l := lineWith(t, out, `"Open"`); strings.Contains(l, "CLOSED") {
		t.Errorf("a running session must be offered plainly, got %q", l)
	}
	if l := lineWith(t, out, "CLOSED window — -s will not reach them"); !strings.HasPrefix(strings.TrimSpace(l), "└ 1 untitled") {
		t.Errorf("an untitled session with no process is closed too, got %q", l)
	}
	// An untitled RUNNING session is offered with the '#' prefix that reaches it
	// — the same label the hook renders for it.
	if l := lineWith(t, out, "reachable with"); !strings.Contains(l, "-s '#anonOPEN'") {
		t.Errorf("a running untitled session must be offered by id prefix, got %q", l)
	}
}

// Unknown is not proof of death here either: with no Claude Code process
// visible at all, provenRunning cannot tell and the heartbeat is all there is —
// marking every session CLOSED would be the same lie in the other direction.
func TestListSessionsMarksNothingWhenLivenessCannotBeProven(t *testing.T) {
	p := sandbox(t)
	initPeer(t, "bob")
	fakeRegistry(t) // an empty native registry: "cannot tell", never "nobody"
	heartbeat(t, p, "bob", "sessOPEN001", "Open")

	out, code := capture(t, "", func() int { return List([]string{"--sessions"}) })
	if code != 0 {
		t.Fatalf("list exited %d: %s", code, out)
	}
	if l := lineWith(t, out, `"Open"`); strings.Contains(l, "CLOSED") {
		t.Errorf("no evidence must not read as evidence of a closed window, got %q", l)
	}
}

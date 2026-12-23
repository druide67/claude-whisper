package cmd

import (
	"encoding/json"
	"io"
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

// --- harness ---------------------------------------------------------------

// sandbox points WHISPER_DIR at a temp dir and returns a store.Paths for it.
// It also clears CLAUDE_CODE_SESSION_ID: since `send` fills the sender identity
// from the environment, the session running `go test` would otherwise stamp its
// own id into every fixture, making the schema assertions depend on who ran the
// suite. Tests that need an identity set one explicitly.
func sandbox(t *testing.T) store.Paths {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("WHISPER_DIR", dir)
	t.Setenv("CLAUDE_CODE_SESSION_ID", "")
	t.Setenv("CLAUDE_PROJECT_DIR", "")
	return store.Paths{Root: dir}
}

// onlyMsg parses the single message pending for peer (fatal otherwise) — the
// readable way to assert on what `send` actually wrote.
func onlyMsg(t *testing.T, p store.Paths, peer string) *msg.Message {
	t.Helper()
	entries, _ := os.ReadDir(p.Inbox(peer))
	var files []string
	for _, e := range entries {
		if isMsg(e.Name()) {
			files = append(files, filepath.Join(p.Inbox(peer), e.Name()))
		}
	}
	if len(files) != 1 {
		t.Fatalf("want exactly 1 message pending for %s, got %d", peer, len(files))
	}
	b, err := os.ReadFile(files[0])
	if err != nil {
		t.Fatalf("read %s: %v", files[0], err)
	}
	m, err := msg.Parse(b)
	if err != nil {
		t.Fatalf("parse %s: %v", files[0], err)
	}
	return m
}

// drainInbox empties a peer's inbox without delivering (test bookkeeping only).
func drainInbox(t *testing.T, p store.Paths, peer string) {
	t.Helper()
	entries, _ := os.ReadDir(p.Inbox(peer))
	for _, e := range entries {
		if isMsg(e.Name()) {
			os.Remove(filepath.Join(p.Inbox(peer), e.Name()))
		}
	}
}

// sendCap runs Send capturing BOTH streams (stdout is swallowed, stderr
// returned): the advisories this lot adds all live on stderr.
func sendCap(t *testing.T, args ...string) (string, int) {
	t.Helper()
	var errOut string
	var code int
	capture(t, "", func() int {
		errOut, code = captureStderr(t, func() int { return Send(args) })
		return code
	})
	return errOut, code
}

// capture swaps os.Stdin/os.Stdout for the duration of fn, feeding stdin and
// returning captured stdout + the exit code.
func capture(t *testing.T, stdin string, fn func() int) (string, int) {
	t.Helper()
	oldIn, oldOut := os.Stdin, os.Stdout
	defer func() { os.Stdin, os.Stdout = oldIn, oldOut }()

	inR, inW, _ := os.Pipe()
	go func() { io.WriteString(inW, stdin); inW.Close() }()
	os.Stdin = inR

	outR, outW, _ := os.Pipe()
	os.Stdout = outW
	done := make(chan string, 1)
	go func() { b, _ := io.ReadAll(outR); done <- string(b) }()

	code := fn()
	outW.Close()
	out := <-done
	inR.Close()
	return out, code
}

// initPeer registers a local peer whose project dir is a fresh temp dir.
func initPeer(t *testing.T, id string) string {
	t.Helper()
	proj := t.TempDir()
	_, code := capture(t, "", func() int { return Init([]string{id, proj}) }) // silence init output
	if code != 0 {
		t.Fatalf("init %s failed (code %d)", id, code)
	}
	return proj
}

func countInbox(p store.Paths, peer string) int { return pendingCount(p, peer) }

// --- send -------------------------------------------------------------------

func TestSendSchemaAndDedup(t *testing.T) {
	p := sandbox(t)
	initPeer(t, "alice")
	initPeer(t, "bob")

	if _, code := capture(t, "", func() int { return Send([]string{"-f", "alice", "-t", "demo", "bob", "hello bob"}) }); code != 0 {
		t.Fatalf("send exit %d", code)
	}
	entries, _ := os.ReadDir(p.Inbox("bob"))
	var msgFile string
	for _, e := range entries {
		if isMsg(e.Name()) {
			msgFile = filepath.Join(p.Inbox("bob"), e.Name())
		}
	}
	if msgFile == "" {
		t.Fatal("no message written")
	}
	b, _ := os.ReadFile(msgFile)
	s := string(b)
	for _, want := range []string{`"from":"alice"`, `"to":"bob"`, `"priority":"normal"`, `"ttl":3600`, `"hop_count":0`, `"thread":"demo"`} {
		if !strings.Contains(s, want) {
			t.Errorf("message missing %s: %s", want, s)
		}
	}
	// A send from outside any session carries none of the identity/routing
	// fields: the on-disk format must stay byte-identical to the historical one
	// for every reader of the layout (menu-bar app, editor extension).
	for _, absent := range []string{"session", "session_id", "from_session", "from_session_id"} {
		if strings.Contains(s, `"`+absent+`"`) {
			t.Errorf("a plain CLI send must not add %q: %s", absent, s)
		}
	}
	// The dedup key is thread-independent: an identical resend within the window
	// is refused — and a refusal is a message that will NOT be delivered, so it
	// exits non-zero (until 26/07/2026 it exited 0 and the sender believed it
	// had sent: a silent loss, the exact opposite of fail-loud).
	if _, code := capture(t, "", func() int { return Send([]string{"-f", "alice", "bob", "hello bob"}) }); code == 0 {
		t.Error("a refused duplicate must exit non-zero")
	}
	if n := countInbox(p, "bob"); n != 1 {
		t.Errorf("dedup: identical resend should be refused, got %d messages want 1", n)
	}
	capture(t, "", func() int { return Send([]string{"-f", "alice", "bob", "different"}) }) // new content → delivered
	if n := countInbox(p, "bob"); n != 2 {
		t.Errorf("distinct content should be delivered, got %d want 2", n)
	}
}

func TestSendUnknownRecipientFailLoud(t *testing.T) {
	sandbox(t)
	initPeer(t, "alice")
	_, code := capture(t, "", func() int { return Send([]string{"-f", "alice", "ghost", "x"}) })
	if code != 1 {
		t.Errorf("send to unknown peer should exit 1, got %d", code)
	}
	// --force overrides
	if _, code := capture(t, "", func() int { return Send([]string{"-f", "alice", "-F", "ghost", "x"}) }); code != 0 {
		t.Errorf("send --force to new peer should exit 0, got %d", code)
	}
}

func TestSendReplyToMalformedAborts(t *testing.T) {
	p := sandbox(t)
	initPeer(t, "alice")
	initPeer(t, "bob")
	_, code := capture(t, "", func() int {
		return Send([]string{"-f", "alice", "-r", "not-a-msg-id", "bob", "x"})
	})
	if code != 1 {
		t.Errorf("malformed --reply-to must abort (exit 1, bash parity), got %d", code)
	}
	if countInbox(p, "bob") != 0 {
		t.Error("aborted send must not write a message")
	}
	// the abort must not have burned the dedup window: an immediate valid retry
	// of the same content goes through
	if _, code := capture(t, "", func() int { return Send([]string{"-f", "alice", "bob", "x"}) }); code != 0 {
		t.Errorf("retry after aborted send should succeed, got exit %d", code)
	}
}

// --- check-inbox ------------------------------------------------------------

func TestCheckInboxDeliverAndArchive(t *testing.T) {
	p := sandbox(t)
	initPeer(t, "alice")
	proj := initPeer(t, "bob")
	t.Chdir(proj)
	capture(t, "", func() int { return Send([]string{"-f", "alice", "bob", "coucou"}) })

	out, code := capture(t, `{"hook_event_name":"UserPromptSubmit","session_id":"sess1234"}`, func() int { return CheckInbox(nil) })
	if code != 0 || !strings.Contains(out, "coucou") || !strings.Contains(out, "whisper") {
		t.Fatalf("delivery failed: code=%d out=%q", code, out)
	}
	if countInbox(p, "bob") != 0 {
		t.Error("message should be archived after a consuming run")
	}
}

func TestCheckInboxEventGatingNoConsume(t *testing.T) {
	p := sandbox(t)
	initPeer(t, "alice")
	proj := initPeer(t, "bob")
	t.Chdir(proj)
	capture(t, "", func() int { return Send([]string{"-f", "alice", "bob", "notif-test"}) })

	// Notification is NOT an injecting event → rendered but NOT consumed.
	out, _ := capture(t, `{"hook_event_name":"Notification","session_id":"sess1234"}`, func() int { return CheckInbox(nil) })
	if !strings.Contains(out, "notif-test") {
		t.Error("Notification should still render")
	}
	if countInbox(p, "bob") != 1 {
		t.Error("Notification must NOT consume the message (fail-closed gating)")
	}
}

// ev builds a hook event with optional session title.
func ev(sid, title string) string {
	e := map[string]string{"hook_event_name": "UserPromptSubmit", "session_id": sid}
	if title != "" {
		e["session_title"] = title
	}
	b, _ := json.Marshal(e)
	return string(b)
}

func TestCheckInboxStarHoldUntilAllSeen(t *testing.T) {
	p := sandbox(t)
	initPeer(t, "alice")
	proj := initPeer(t, "bob")
	t.Chdir(proj)
	// register two live sessions first (empty inbox)
	capture(t, ev("sessAAAA1", ""), func() int { return CheckInbox(nil) })
	capture(t, ev("sessBBBB2", ""), func() int { return CheckInbox(nil) })
	capture(t, "", func() int { return Send([]string{"-f", "alice", "-s", "*", "bob", "holdstar"}) })

	out, _ := capture(t, ev("sessAAAA1", ""), func() int { return CheckInbox(nil) })
	if !strings.Contains(out, "holdstar") {
		t.Fatal("'*' must render to session A")
	}
	if countInbox(p, "bob") != 1 {
		t.Fatal("'*' must be HELD until every live session has seen it")
	}
	out, _ = capture(t, ev("sessBBBB2", ""), func() int { return CheckInbox(nil) })
	if !strings.Contains(out, "holdstar") {
		t.Fatal("'*' must render to session B too")
	}
	if countInbox(p, "bob") != 0 {
		t.Fatal("'*' must be archived once all live sessions saw it")
	}
	// A re-run of A must not re-inject (no duplicate)
	out, _ = capture(t, ev("sessAAAA1", ""), func() int { return CheckInbox(nil) })
	if strings.Contains(out, "holdstar") {
		t.Error("archived '*' re-injected")
	}
}

// --- targeted session routing -------------------------------------------------

func TestTargetedOnlyMatchingSessionDelivers(t *testing.T) {
	p := sandbox(t)
	initPeer(t, "alice")
	proj := initPeer(t, "bob")
	t.Chdir(proj)
	capture(t, "", func() int { return Send([]string{"-f", "alice", "-s", "SEO", "bob", "pour-seo"}) })

	// wrong title → invisible, not consumed
	out, _ := capture(t, ev("sessDEV12", "DEV"), func() int { return CheckInbox(nil) })
	if strings.Contains(out, "pour-seo") {
		t.Fatal("targeted message rendered to the WRONG session")
	}
	// anonymous → invisible
	out, _ = capture(t, ev("sessANON1", ""), func() int { return CheckInbox(nil) })
	if strings.Contains(out, "pour-seo") {
		t.Fatal("targeted message rendered to an anonymous session")
	}
	if countInbox(p, "bob") != 1 {
		t.Fatal("message must still be waiting")
	}
	// matching title → delivered + archived (exactly-once)
	out, _ = capture(t, ev("sessSEO12", "SEO"), func() int { return CheckInbox(nil) })
	if !strings.Contains(out, "pour-seo") {
		t.Fatal("targeted message NOT delivered to the matching session")
	}
	if countInbox(p, "bob") != 0 {
		t.Error("delivered targeted message must be archived")
	}
	// homonym arriving later: nothing left
	out, _ = capture(t, ev("sessSEO34", "SEO"), func() int { return CheckInbox(nil) })
	if strings.Contains(out, "pour-seo") {
		t.Error("second homonym must not re-render (exactly-once)")
	}
}

func TestTargetedDegradedSessionNeverConsumes(t *testing.T) {
	p := sandbox(t)
	initPeer(t, "alice")
	proj := initPeer(t, "bob")
	t.Chdir(proj)
	capture(t, "", func() int { return Send([]string{"-f", "alice", "-s", "SEO", "bob", "secret-seo"}) })
	// degraded: invalid session id — even with a matching title in the event,
	// an identity that can't be proven must never consume someone's mail
	out, _ := capture(t, `{"hook_event_name":"UserPromptSubmit","session_id":"!!","session_title":"SEO"}`,
		func() int { return CheckInbox(nil) })
	if strings.Contains(out, "secret-seo") {
		t.Fatal("degraded session consumed a targeted message")
	}
	if countInbox(p, "bob") != 1 {
		t.Fatal("message must still be in inbox")
	}
}

func TestTargetedEscalationAfterTimeout(t *testing.T) {
	p := sandbox(t)
	initPeer(t, "alice")
	proj := initPeer(t, "bob")
	t.Chdir(proj)
	// The metadata-only fate is opt-in (WHISPER_ESCALATE_MODE).
	t.Setenv("WHISPER_ESCALATE_MODE", "metadata")
	capture(t, "", func() int { return Send([]string{"-f", "alice", "-s", "Ghost", "bob", "contenu-prive"}) })
	t.Setenv("WHISPER_ROUTE_TIMEOUT", "0")
	// age the message past the (zero) timeout
	entries, _ := os.ReadDir(p.Inbox("bob"))
	old := time.Now().Add(-time.Minute)
	_ = os.Chtimes(filepath.Join(p.Inbox("bob"), entries[0].Name()), old, old)

	out, _ := capture(t, ev("sessANY12", "Autre"), func() int { return CheckInbox(nil) })
	if !strings.Contains(out, "undelivered") || !strings.Contains(out, "Ghost") {
		t.Fatalf("escalation banner missing: %q", out)
	}
	if strings.Contains(out, "contenu-prive") {
		t.Error("escalation must be METADATA ONLY, never the content")
	}
	if countInbox(p, "bob") != 0 {
		t.Error("escalated message must be archived")
	}
	// The banner was rendered AND journaled by this very run: the unrouted
	// condition is resolved, so the sentinel written at escalation must be
	// cleared before the run ends (it only survives a crash mid-escalation).
	warns, _ := filepath.Glob(filepath.Join(p.Warnings(), "unrouted-*.warn"))
	if len(warns) != 0 {
		t.Errorf("rendered escalation must clear its unrouted sentinel, found %v", warns)
	}
	b, err := os.ReadFile(filepath.Join(p.State(), "delivery.log"))
	if err != nil || !strings.Contains(string(b), "(escalated)") {
		t.Errorf("escalation must be journaled: %v %s", err, b)
	}
}

func TestStarNeverEscalates(t *testing.T) {
	p := sandbox(t)
	initPeer(t, "alice")
	proj := initPeer(t, "bob")
	t.Chdir(proj)
	// one live session marks it seen; a second (silent) session holds it
	capture(t, ev("sessAAAA1", ""), func() int { return CheckInbox(nil) })
	capture(t, ev("sessBBBB2", ""), func() int { return CheckInbox(nil) })
	capture(t, "", func() int { return Send([]string{"-f", "alice", "-s", "*", "bob", "fyi"}) })
	t.Setenv("WHISPER_ROUTE_TIMEOUT", "0")
	capture(t, ev("sessAAAA1", ""), func() int { return CheckInbox(nil) })
	if countInbox(p, "bob") != 1 {
		t.Fatal("'*' must never be escalated/archived before the grace expires")
	}
}

func TestReidentificationAfterRename(t *testing.T) {
	p := sandbox(t)
	initPeer(t, "alice")
	proj := initPeer(t, "bob")
	t.Chdir(proj)
	// session lives as "Old"
	capture(t, ev("sessRENAM1", "Old"), func() int { return CheckInbox(nil) })
	// a message targets "Old", arriving BEFORE the rename
	capture(t, "", func() int { return Send([]string{"-f", "alice", "-s", "Old", "bob", "pre-rename"}) })
	entries, _ := os.ReadDir(p.Inbox("bob"))
	f := filepath.Join(p.Inbox("bob"), entries[0].Name())
	past := time.Now().Add(-time.Hour)
	_ = os.Chtimes(f, past, past)
	// the session prompts under its NEW title → rename observed → re-identify
	out, _ := capture(t, ev("sessRENAM1", "New"), func() int { return CheckInbox(nil) })
	if !strings.Contains(out, "pre-rename") {
		t.Fatal("pre-rename message must be re-identified and delivered")
	}
	if countInbox(p, "bob") != 0 {
		t.Error("re-identified message must be archived")
	}

	// A message to "Old" sent AFTER the rename still finds its last carrier
	// while no running session carries "Old" (senders copy names from old banners)…
	capture(t, "", func() int { return Send([]string{"-f", "alice", "-s", "Old", "bob", "post-rename"}) })
	out, _ = capture(t, ev("sessRENAM1", "New"), func() int { return CheckInbox(nil) })
	if !strings.Contains(out, "post-rename") {
		t.Fatal("a name's last carrier gets its mail while nobody else carries it")
	}
	// …but once another running session carries "Old", the name is theirs.
	fakeRegistry(t, "sessRENAM1", "sessNEWOLD")
	capture(t, ev("sessNEWOLD", "Old"), func() int { return CheckInbox(nil) })
	capture(t, "", func() int { return Send([]string{"-f", "alice", "-s", "Old", "bob", "for-the-new-old"}) })
	out, _ = capture(t, ev("sessRENAM1", "New"), func() int { return CheckInbox(nil) })
	if strings.Contains(out, "for-the-new-old") {
		t.Fatal("a name carried by another running session is no longer the old carrier's")
	}
	if out, _ = capture(t, ev("sessNEWOLD", "Old"), func() int { return CheckInbox(nil) }); !strings.Contains(out, "for-the-new-old") {
		t.Fatalf("the current carrier of the name reads it: %q", out)
	}
}

func TestVerifyBeforeClaimTranscriptWins(t *testing.T) { // E1
	p := sandbox(t)
	initPeer(t, "alice")
	proj := initPeer(t, "bob")
	t.Chdir(proj)
	// transcript says "Right" (last custom-title record); event lags on "Wrong"
	transcript := filepath.Join(t.TempDir(), "sess.jsonl")
	_ = os.WriteFile(transcript, []byte(
		`{"type":"custom-title","customTitle":"Wrong","sessionId":"x"}`+"\n"+
			`{"type":"custom-title","customTitle":"Right","sessionId":"x"}`+"\n"), 0o600)
	evJSON := `{"hook_event_name":"UserPromptSubmit","session_id":"sessE1XX1","session_title":"Wrong","transcript_path":"` + transcript + `"}`

	capture(t, "", func() int { return Send([]string{"-f", "alice", "-s", "Right", "bob", "pour-right"}) })
	out, _ := capture(t, evJSON, func() int { return CheckInbox(nil) })
	if !strings.Contains(out, "pour-right") {
		t.Fatal("the transcript title must override the lagging event title")
	}
	capture(t, "", func() int { return Send([]string{"-f", "alice", "-s", "Wrong", "bob", "pour-wrong"}) })
	out, _ = capture(t, evJSON, func() int { return CheckInbox(nil) })
	if strings.Contains(out, "pour-wrong") {
		t.Fatal("the stale event title must not be used to claim")
	}
	if countInbox(p, "bob") != 1 {
		t.Error("mis-targeted message must wait")
	}
}

// --- targeted session routing, by id ------------------------------------------

// putMsg writes a message file straight into dir, bypassing `send`: these tests
// need messages in places send would never write to (a claim dir, another peer's
// inbox) and fields send does not expose (a raw session_id target).
func putMsg(t *testing.T, dir string, m *msg.Message) string {
	t.Helper()
	if err := store.EnsureDir(dir); err != nil {
		t.Fatal(err)
	}
	if m.Timestamp == "" {
		m.Timestamp = msg.FormatTimestamp(time.Now())
	}
	b, err := msg.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	f := filepath.Join(dir, m.ID+".json")
	if err := os.WriteFile(f, b, 0o600); err != nil {
		t.Fatal(err)
	}
	return f
}

// TestTargetedByIDReachesATitlelessSession is the point of id routing: measured
// 26/07/2026, the peers carrying the most waiting time ran sessions with no
// title, which title-only routing could never address.
func TestTargetedByIDReachesATitlelessSession(t *testing.T) {
	p := sandbox(t)
	initPeer(t, "alice")
	proj := initPeer(t, "bob")
	t.Chdir(proj)
	putMsg(t, p.Inbox("bob"), &msg.Message{
		ID: "msg-1000-aa01", From: "alice", To: "bob",
		Content: "for-session-B", SessionID: "sessBBBB2",
	})

	// The other anonymous session must not see it — before id routing, one of
	// the two would have consumed it on a coin flip.
	out, _ := capture(t, ev("sessAAAA1", ""), func() int { return CheckInbox(nil) })
	if strings.Contains(out, "for-session-B") {
		t.Fatal("id-targeted message rendered to the WRONG session")
	}
	if countInbox(p, "bob") != 1 {
		t.Fatal("message must still be waiting")
	}
	// A session that cannot prove its identity never consumes a targeted message.
	out, _ = capture(t, `{"hook_event_name":"UserPromptSubmit","session_id":"!!"}`,
		func() int { return CheckInbox(nil) })
	if strings.Contains(out, "for-session-B") || countInbox(p, "bob") != 1 {
		t.Fatal("degraded session consumed an id-targeted message")
	}
	// The addressed session gets it, exactly once, with no title anywhere.
	out, _ = capture(t, ev("sessBBBB2", ""), func() int { return CheckInbox(nil) })
	if !strings.Contains(out, "for-session-B") {
		t.Fatal("id-targeted message NOT delivered to the addressed session")
	}
	if countInbox(p, "bob") != 0 {
		t.Error("delivered id-targeted message must be archived")
	}
}

// TestTargetedIDBeatsTitle pins the trust order: the id decides alone, so a
// title that matches must not rescue a delivery the id denies.
func TestTargetedIDBeatsTitle(t *testing.T) {
	p := sandbox(t)
	initPeer(t, "alice")
	proj := initPeer(t, "bob")
	t.Chdir(proj)
	putMsg(t, p.Inbox("bob"), &msg.Message{
		ID: "msg-1000-bb01", From: "alice", To: "bob",
		Content: "id-decides", Session: "SEO", SessionID: "sessOTHER1",
	})

	out, _ := capture(t, ev("sessSEO123", "SEO"), func() int { return CheckInbox(nil) })
	if strings.Contains(out, "id-decides") {
		t.Fatal("a matching title must not override a mismatching id")
	}
	if countInbox(p, "bob") != 1 {
		t.Fatal("message must still be waiting")
	}
	// Symmetrically, the addressed session takes it even though its title is
	// NOT the one in the message: the title is not part of the decision.
	out, _ = capture(t, ev("sessOTHER1", "DEV"), func() int { return CheckInbox(nil) })
	if !strings.Contains(out, "id-decides") {
		t.Fatal("the addressed id must be served regardless of the title field")
	}
	if countInbox(p, "bob") != 0 {
		t.Error("delivered message must be archived")
	}
}

// TestTargetedByIDPendingThenFallsBackPeerLevel covers the fate of a message
// AUTO-addressed (by the reply path, `-r`) to a session that never comes back:
// visible at once via a sentinel, never consumed by a bystander while it waits,
// and — once the timeout passes — delivered here IN FULL rather than archived
// behind a metadata-only banner.
//
// Rewritten 27/07/2026 (it asserted the escalation for this case). An address
// nobody asked for must not cost a delivery: the automatic target is a DEFAULT,
// and before it existed this very message reached the first session to prompt.
// The metadata-only escalation stays for an operator's explicit -s, covered by
// TestTargetedEscalationAfterTimeout.
func TestTargetedByIDPendingThenFallsBackPeerLevel(t *testing.T) {
	p := sandbox(t)
	initPeer(t, "alice")
	proj := initPeer(t, "bob")
	t.Chdir(proj)
	f := putMsg(t, p.Inbox("bob"), &msg.Message{
		ID: "msg-1000-cc01", From: "alice", To: "bob",
		Content: "private-payload", SessionID: "sessGONE12",
	})

	capture(t, ev("sessHERE12", ""), func() int { return CheckInbox(nil) })
	warns, _ := filepath.Glob(filepath.Join(p.Warnings(), "unrouted-pending-*.warn"))
	if len(warns) != 1 {
		t.Fatalf("an id nobody live carries must be flagged NOW, found %d sentinels", len(warns))
	}
	b, _ := os.ReadFile(warns[0])
	if !strings.Contains(string(b), "sessGONE12") {
		t.Errorf("the pending sentinel must name the unreachable id: %s", b)
	}

	t.Setenv("WHISPER_ROUTE_TIMEOUT", "0")
	old := time.Now().Add(-2 * time.Hour)
	_ = os.Chtimes(f, old, old)
	out, _ := capture(t, ev("sessHERE12", ""), func() int { return CheckInbox(nil) })
	if !strings.Contains(out, "private-payload") {
		t.Fatalf("an automatic target that expired must be delivered IN FULL, not archived: %q", out)
	}
	if !strings.Contains(out, "re-routed") || !strings.Contains(out, "sessGONE12") {
		t.Errorf("the reader must be told it was aimed at another conversation: %q", out)
	}
	if countInbox(p, "bob") != 0 {
		t.Error("the fallback consumes: nobody else must get it a second time")
	}
	warns, _ = filepath.Glob(filepath.Join(p.Warnings(), "unrouted-*.warn"))
	if len(warns) != 0 {
		t.Errorf("a delivered message must leave no unrouted sentinel behind, found %v", warns)
	}
}

func TestSendSessionGrammar(t *testing.T) {
	sandbox(t)
	initPeer(t, "alice")
	initPeer(t, "bob")
	if _, code := capture(t, "", func() int {
		return Send([]string{"-f", "alice", "-s", "bad\ntitle", "bob", "x"})
	}); code != 1 {
		t.Error("control chars in -s must abort")
	}
	long := strings.Repeat("a", 65)
	if _, code := capture(t, "", func() int {
		return Send([]string{"-f", "alice", "-s", long, "bob", "x"})
	}); code != 1 {
		t.Error("65-rune title must abort")
	}
	if _, code := capture(t, "", func() int {
		return Send([]string{"-f", "alice", "-s", "*", "bob", "broadcast-ok"})
	}); code != 0 {
		t.Error("-s '*' must be accepted")
	}
}

func TestCheckInboxArchiveFailureFailsLoud(t *testing.T) { // archive failure + claim recovery
	p := sandbox(t)
	initPeer(t, "alice")
	proj := initPeer(t, "bob")
	t.Chdir(proj)
	capture(t, "", func() int { return Send([]string{"-f", "alice", "bob", "stuck"}) })

	// Sabotage: a regular file where archive/ should be → rename must fail.
	if err := os.WriteFile(p.Archive(), []byte("not a dir"), 0o644); err != nil {
		t.Fatal(err)
	}
	out, _ := capture(t, ev("sess1234", ""), func() int { return CheckInbox(nil) })
	if !strings.Contains(out, "stuck") {
		t.Fatal("message should still render")
	}
	warns, _ := filepath.Glob(filepath.Join(p.Warnings(), "delivery-retry-*.warn"))
	if len(warns) != 1 {
		t.Fatalf("archive failure must write a delivery-retry sentinel, found %d", len(warns))
	}
	// Still deliverable: the failed claim is re-inboxed and re-rendered next run.
	out, _ = capture(t, ev("sess1234", ""), func() int { return CheckInbox(nil) })
	if !strings.Contains(out, "stuck") {
		t.Fatal("message must stay deliverable while archiving is broken")
	}

	// Repair: archive works again → next run delivers and clears the sentinel.
	os.Remove(p.Archive())
	capture(t, ev("sess1234", ""), func() int { return CheckInbox(nil) })
	if countInbox(p, "bob") != 0 {
		t.Error("message should archive once the failure is repaired")
	}
	if n := len(globClaims(p)); n != 0 {
		t.Errorf("no claim should remain, found %d", n)
	}
	warns, _ = filepath.Glob(filepath.Join(p.Warnings(), "delivery-retry-*.warn"))
	if len(warns) != 0 {
		t.Error("resolved delivery-retry sentinel must be auto-cleared")
	}
}

func globClaims(p store.Paths) []string {
	out, _ := filepath.Glob(filepath.Join(p.Root, "run", "claims", "*", "msg-*.json"))
	return out
}

// --- the addressee decides which inbox, always ---------------------------------

// deadSession registers sid in peer's registry with an expired heartbeat, so the
// next consuming run garbage-collects it.
func deadSession(t *testing.T, p store.Paths, peer, sid string) {
	t.Helper()
	t.Setenv("WHISPER_SESSION_GRACE", "10")
	ms := multi.Load(p.MultiState(peer))
	ms.Heartbeat(sid, "", time.Now().Unix()-1000)
	if err := multi.Save(p.MultiState(peer), ms); err != nil {
		t.Fatal(err)
	}
}

// TestDeadClaimGoesBackToItsOWNRecipient — run/claims/ is a GLOBAL directory
// keyed by session id, and until 26/07/2026 reinboxClaims returned whatever it
// found there into the inbox of the peer whose hook happened to be running.
func TestDeadClaimGoesBackToItsOWNRecipient(t *testing.T) {
	p := sandbox(t)
	initPeer(t, "alice")
	initPeer(t, "carol")
	proj := initPeer(t, "bob")
	t.Chdir(proj)
	putMsg(t, filepath.Join(p.Root, "run", "claims", "sessDEAD12"), &msg.Message{
		ID: "msg-1000-dd01", From: "alice", To: "carol", Content: "carols-mail",
	})
	deadSession(t, p, "bob", "sessDEAD12")

	out, _ := capture(t, ev("sessBOB1234", ""), func() int { return CheckInbox(nil) })
	if strings.Contains(out, "carols-mail") {
		t.Fatal("bob rendered a message addressed to carol")
	}
	if countInbox(p, "bob") != 0 {
		t.Fatal("carol's message must never land in bob's inbox")
	}
	if countInbox(p, "carol") != 1 {
		t.Fatal("the re-inboxed message must go to its own recipient")
	}
	if n := len(globClaims(p)); n != 0 {
		t.Errorf("the dead claim must be emptied, %d file(s) left", n)
	}
}

// TestForeignLiveClaimIsLeftAlone — one registry per peer, one claims tree for
// all of them, so reclaimUnknown saw every OTHER peer's sessions as "unknown"
// and reclaimed their live claims. Racing a claim's archive is a double
// delivery: the loser's rename fails with ENOENT, which archiveFile reports as
// success, while the file is back in an inbox to be delivered again.
func TestForeignLiveClaimIsLeftAlone(t *testing.T) {
	p := sandbox(t)
	initPeer(t, "alice")
	initPeer(t, "carol")
	proj := initPeer(t, "bob")
	t.Chdir(proj)
	claim := putMsg(t, filepath.Join(p.Root, "run", "claims", "sessCAROL12"), &msg.Message{
		ID: "msg-1000-ee01", From: "alice", To: "carol", Content: "in-flight-for-carol",
	})

	out, _ := capture(t, ev("sessBOB1234", ""), func() int { return CheckInbox(nil) })
	if strings.Contains(out, "in-flight-for-carol") {
		t.Fatal("bob rendered a message another peer's session was delivering")
	}
	if !fileExists(claim) {
		t.Fatal("bob's hook moved a foreign LIVE claim — that races its archive")
	}
	if countInbox(p, "bob") != 0 || countInbox(p, "carol") != 0 {
		t.Error("an in-flight foreign claim must not be re-inboxed anywhere")
	}
}

// TestStrayInTheWrongInboxIsSentHomeLoudly — the inbox directory was taken as
// proof of the addressee. It is not one, so `to` is checked before anything is
// rendered, and a stray goes home rather than being dropped or read by the
// wrong peer. The sentinel is NOT cleared on success: the delivery is repaired,
// the defect that misplaced the file is not.
func TestStrayInTheWrongInboxIsSentHomeLoudly(t *testing.T) {
	p := sandbox(t)
	initPeer(t, "alice")
	initPeer(t, "carol")
	proj := initPeer(t, "bob")
	t.Chdir(proj)
	putMsg(t, p.Inbox("bob"), &msg.Message{
		ID: "msg-1000-ff01", From: "alice", To: "carol", Content: "not-for-bob",
	})
	// A run/processing stray addressed elsewhere used to be skipped forever.
	putMsg(t, filepath.Join(p.Root, "run", "processing"), &msg.Message{
		ID: "msg-1000-ff02", From: "alice", To: "carol", Content: "stranded-for-carol",
	})

	out, _ := capture(t, ev("sessBOB1234", ""), func() int { return CheckInbox(nil) })
	for _, leak := range []string{"not-for-bob", "stranded-for-carol"} {
		if strings.Contains(out, leak) {
			t.Fatalf("bob rendered %q, which is addressed to carol", leak)
		}
	}
	if countInbox(p, "bob") != 0 {
		t.Error("the stray must leave bob's inbox")
	}
	if countInbox(p, "carol") != 2 {
		t.Errorf("both strays must reach carol, got %d", countInbox(p, "carol"))
	}
	warns, _ := filepath.Glob(filepath.Join(p.Warnings(), "misfiled-*.warn"))
	if len(warns) != 2 {
		t.Errorf("each misfiled message must stay visible, found %d sentinel(s)", len(warns))
	}
}

// TestUnusableMessageStaysPutAndFailsLoud — a msg-*.json is always complete
// (every writer goes through AtomicWrite), so one that cannot be parsed, or that
// names no valid recipient, is a real defect holding a real message. Skipping it
// in silence stalled it forever with nothing to see.
func TestUnusableMessageStaysPutAndFailsLoud(t *testing.T) {
	p := sandbox(t)
	initPeer(t, "alice")
	proj := initPeer(t, "bob")
	t.Chdir(proj)
	if err := os.WriteFile(filepath.Join(p.Inbox("bob"), "msg-1000-9a01.json"),
		[]byte("{ truncated"), 0o600); err != nil {
		t.Fatal(err)
	}
	putMsg(t, p.Inbox("bob"), &msg.Message{
		ID: "msg-1000-9a02", From: "alice", To: "../escape", Content: "bad-recipient",
	})

	out, _ := capture(t, ev("sessBOB1234", ""), func() int { return CheckInbox(nil) })
	if strings.Contains(out, "bad-recipient") {
		t.Fatal("a message with an unusable recipient must not be delivered to whoever is around")
	}
	if countInbox(p, "bob") != 2 {
		t.Error("an unusable message must stay exactly where a human can find it")
	}
	warns, _ := filepath.Glob(filepath.Join(p.Warnings(), "undeliverable-*.warn"))
	if len(warns) != 2 {
		t.Errorf("both unusable messages must be flagged, found %d", len(warns))
	}

	// Repair the recipient by hand: the condition is resolved, so the sentinel
	// must go away on its own — every message goes through the check, not just
	// the suspicious ones.
	putMsg(t, p.Inbox("bob"), &msg.Message{
		ID: "msg-1000-9a02", From: "alice", To: "bob", Content: "bad-recipient",
	})
	out, _ = capture(t, ev("sessBOB1234", ""), func() int { return CheckInbox(nil) })
	if !strings.Contains(out, "bad-recipient") {
		t.Error("the repaired message must be delivered")
	}
	warns, _ = filepath.Glob(filepath.Join(p.Warnings(), "undeliverable-msg-1000-9a02.warn"))
	if len(warns) != 0 {
		t.Error("a resolved undeliverable sentinel must be auto-cleared")
	}
}

// --- spool-server -----------------------------------------------------------

func spoolDep(t *testing.T, peer, payload string) (string, int) {
	t.Helper()
	t.Setenv("SSH_ORIGINAL_COMMAND", "deposit")
	return capture(t, payload, func() int { return SpoolServer([]string{peer}) })
}

func TestSpoolDepositFromForce(t *testing.T) {
	sandbox(t)
	initPeer(t, "bob")
	initPeer(t, "remote-agent")
	// from != peer → identity spoof rejected
	_, code := spoolDep(t, "remote-agent", `{"id":"msg-1-aa","from":"bob","to":"bob","content":"x"}`)
	if code != 1 {
		t.Errorf("from-force: spoof should be rejected (exit 1), got %d", code)
	}
}

func TestSpoolDepositMalformedRejected(t *testing.T) {
	p := sandbox(t)
	initPeer(t, "bob")
	initPeer(t, "remote-agent")
	// ttl wrongly typed → check-inbox could never parse it → deposit must refuse
	_, code := spoolDep(t, "remote-agent", `{"id":"msg-1-aa","from":"remote-agent","to":"bob","content":"x","ttl":"not-an-int"}`)
	if code != 1 {
		t.Errorf("malformed-typed message should be refused, got exit %d", code)
	}
	if countInbox(p, "bob") != 0 {
		t.Error("malformed message must NOT be written to inbox")
	}
}

func TestSpoolDepositTraversalRejected(t *testing.T) {
	sandbox(t)
	initPeer(t, "remote-agent")
	for _, to := range []string{"../../../etc", "../evil", "a/b"} {
		_, code := spoolDep(t, "remote-agent", `{"id":"msg-1-aa","from":"remote-agent","to":"`+to+`","content":"x"}`)
		if code != 1 {
			t.Errorf("traversal to=%q should be rejected, got %d", to, code)
		}
	}
}

func TestSpoolDepositBacklogCap(t *testing.T) {
	p := sandbox(t)
	initPeer(t, "bob")
	initPeer(t, "remote-agent")
	t.Setenv("WHISPER_SPOOL_MAX_PENDING", "2")
	dep := func(i int) (string, int) {
		return spoolDep(t, "remote-agent",
			`{"id":"msg-`+string(rune('1'+i))+`-aa","from":"remote-agent","to":"bob","content":"x"}`)
	}
	for i := 0; i < 2; i++ {
		if _, code := dep(i); code != 0 {
			t.Fatalf("deposit %d under cap should succeed, got %d", i, code)
		}
	}
	if _, code := dep(2); code != 1 {
		t.Errorf("deposit over cap must be refused (exit 1), got %d", code)
	}
	if countInbox(p, "bob") != 2 {
		t.Errorf("inbox must stay at cap, got %d", countInbox(p, "bob"))
	}
	warns, _ := filepath.Glob(filepath.Join(p.Warnings(), "spool-inbox-full-*.warn"))
	if len(warns) != 1 {
		t.Fatalf("over-cap deposit must write a spool-inbox-full sentinel, found %d", len(warns))
	}
	// Drain one, deposit fits again → accepted and sentinel auto-cleared.
	entries, _ := os.ReadDir(p.Inbox("bob"))
	os.Remove(filepath.Join(p.Inbox("bob"), entries[0].Name()))
	if _, code := dep(3); code != 0 {
		t.Errorf("deposit after drain should succeed, got %d", code)
	}
	warns, _ = filepath.Glob(filepath.Join(p.Warnings(), "spool-inbox-full-*.warn"))
	if len(warns) != 0 {
		t.Error("resolved spool-inbox-full sentinel must be auto-cleared")
	}
}

func TestSpoolUnknownVerbNotExecuted(t *testing.T) {
	sandbox(t)
	initPeer(t, "remote-agent")
	t.Setenv("SSH_ORIGINAL_COMMAND", "rm -rf /")
	_, code := capture(t, "", func() int { return SpoolServer([]string{"remote-agent"}) })
	if code != 1 {
		t.Errorf("unknown verb should be rejected (exit 1), got %d", code)
	}
}

// --- init settings.json guard ---------------------------------------------

func TestInstallHookDoesNotClobberMalformedSettings(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	// installHook only runs when WHISPER_DIR == ~/.claude-whisper
	t.Setenv("WHISPER_DIR", filepath.Join(home, ".claude-whisper"))

	settingsDir := filepath.Join(home, ".claude")
	os.MkdirAll(settingsDir, 0o755)
	settings := filepath.Join(settingsDir, "settings.json")
	malformed := `{"model":"opus",}` // trailing comma — invalid JSON
	os.WriteFile(settings, []byte(malformed), 0o644)

	status := installHook(store.New())
	if !strings.Contains(status, "unparseable") {
		t.Errorf("expected installHook to skip on unparseable settings, got %q", status)
	}
	got, _ := os.ReadFile(settings)
	if string(got) != malformed {
		t.Errorf("settings.json was clobbered: %q", got)
	}
}

func TestTruncRunesUTF8Safe(t *testing.T) {
	s := "héllo wörld ✓✓✓"
	got := truncRunes(s, 7)
	if got != "héllo w" {
		t.Errorf("truncRunes = %q, want %q", got, "héllo w")
	}
	if truncRunes("short", 300) != "short" {
		t.Error("no-op expected under the limit")
	}
	for _, r := range truncRunes(s, 13) {
		if r == '�' {
			t.Fatal("truncation produced an invalid rune")
		}
	}
}

func TestSpoolDepositSessionValidation(t *testing.T) {
	p := sandbox(t)
	initPeer(t, "bob")
	initPeer(t, "remote-agent")
	// hostile title from the network → refused
	_, code := spoolDep(t, "remote-agent",
		`{"id":"msg-1-aa","from":"remote-agent","to":"bob","content":"x","session":"evil\ntitle"}`)
	if code != 1 {
		t.Error("control chars in session target must be refused at deposit")
	}
	if countInbox(p, "bob") != 0 {
		t.Error("refused deposit must not write")
	}
	// unknown-but-valid title → accepted with a routing advisory in the reply
	out, code := spoolDep(t, "remote-agent",
		`{"id":"msg-2-bb","from":"remote-agent","to":"bob","content":"x","session":"NoSuchSession"}`)
	if code != 0 || !strings.Contains(out, "deposited") {
		t.Fatalf("valid targeted deposit must succeed: %q", out)
	}
	if !strings.Contains(out, "warning") || !strings.Contains(out, "NoSuchSession") {
		t.Errorf("deposit reply must carry the routing advisory, got %q", out)
	}
}

// The deposit reply is the ONLY channel through which a remote peer learns
// anything about local routing, and it got both halves wrong: it judged the
// target on the heartbeat (36 h — silent in the most frequent case there is, a
// window closed this morning), and it announced an escalation for an address
// that falls back peer-level IN FULL. A remote agent reported its reply blocked
// for the day about a message the next prompt delivered.
func TestSpoolDepositAdvisoryProvesTheTargetAndNamesTheRightFate(t *testing.T) {
	p := sandbox(t)
	initPeer(t, "bob")
	initPeer(t, "remote-agent")
	fakeRegistry(t, "sessLIVE001") // the only session that owns a process
	heartbeat(t, p, "bob", "sessLIVE001", "Live")
	heartbeat(t, p, "bob", "sessSHUT001", "Ops") // fresh heartbeat, window closed

	// An auto-addressed reply (session_id, no title) aimed at a closed window.
	out, code := spoolDep(t, "remote-agent",
		`{"id":"msg-1000-aa01","from":"remote-agent","to":"bob","content":"x","session_id":"sessSHUT001"}`)
	if code != 0 {
		t.Fatalf("a valid deposit must succeed: %q", out)
	}
	if !strings.Contains(out, "warning") {
		t.Errorf("a heartbeat is not an open window — the sender must be told, got %q", out)
	}
	if strings.Contains(out, "escalated") || !strings.Contains(out, "peer-level, in full") {
		t.Errorf("an automatic id address falls back peer-level in full, it is never escalated: %q", out)
	}

	// Same address, a session that really is running: nothing to warn about.
	out, code = spoolDep(t, "remote-agent",
		`{"id":"msg-1000-aa02","from":"remote-agent","to":"bob","content":"x","session_id":"sessLIVE001"}`)
	if code != 0 || strings.Contains(out, "warning") {
		t.Errorf("a running target must be confirmed silently, got %q", out)
	}

	// A title carried only by a closed window is not a route either. Its fate
	// follows WHISPER_ESCALATE_MODE: re-routed in full by default,
	// metadata only when the operator asks for the old contract.
	out, code = spoolDep(t, "remote-agent",
		`{"id":"msg-1000-aa03","from":"remote-agent","to":"bob","content":"x","session":"Ops"}`)
	if code != 0 {
		t.Fatalf("a valid deposit must succeed: %q", out)
	}
	if !strings.Contains(out, "warning") || !strings.Contains(out, `"Ops"`) {
		t.Errorf("a title whose only carrier is closed must be advised, got %q", out)
	}
	if !strings.Contains(out, "re-routed in full") || strings.Contains(out, "metadata") {
		t.Errorf("the default fate of an explicit address is a full re-route: %q", out)
	}
	t.Setenv("WHISPER_ESCALATE_MODE", "metadata")
	out, _ = spoolDep(t, "remote-agent",
		`{"id":"msg-1000-aa04","from":"remote-agent","to":"bob","content":"x","session":"Ops"}`)
	if !strings.Contains(out, "metadata only") {
		t.Errorf("metadata mode must be named to the remote sender: %q", out)
	}
	// A '#' prefix of a RUNNING session is a route: nothing to warn about.
	out, code = spoolDep(t, "remote-agent",
		`{"id":"msg-1000-aa05","from":"remote-agent","to":"bob","content":"x","session":"#sessLIVE"}`)
	if code != 0 || strings.Contains(out, "warning") {
		t.Errorf("a prefix of a running session must be accepted silently: %q", out)
	}
}

func TestSpoolDepositIdempotentOnArchivedId(t *testing.T) {
	p := sandbox(t)
	initPeer(t, "alice")
	proj := initPeer(t, "bob")
	initPeer(t, "remote-agent")
	t.Chdir(proj)
	payload := `{"id":"msg-3-cc","from":"remote-agent","to":"bob","content":"once"}`
	if _, code := spoolDep(t, "remote-agent", payload); code != 0 {
		t.Fatal("first deposit must succeed")
	}
	capture(t, ev("sess1234", ""), func() int { return CheckInbox(nil) }) // delivered + archived
	if countInbox(p, "bob") != 0 {
		t.Fatal("precondition: message must be archived")
	}
	// transport retry after a lost ack: same id again → idempotent success,
	// nothing re-enters the inbox, the archive is not overwritten
	out, code := spoolDep(t, "remote-agent", payload)
	if code != 0 || !strings.Contains(out, "deposited") {
		t.Errorf("retry on archived id must be idempotent success, got code=%d %q", code, out)
	}
	if countInbox(p, "bob") != 0 {
		t.Error("retry must NOT re-deliver")
	}
}

func TestOnlyUserPromptSubmitConsumes(t *testing.T) {
	p := sandbox(t)
	initPeer(t, "alice")
	proj := initPeer(t, "bob")
	t.Chdir(proj)
	capture(t, "", func() int { return Send([]string{"-f", "alice", "bob", "precieux"}) })
	// SessionStart and the empty event render but NEVER consume: their stdout
	// injection is unproven — 3 real messages were archived toward nobody.
	for _, evJSON := range []string{
		`{"hook_event_name":"SessionStart","session_id":"sess1234"}`,
		``,
		`{"hook_event_name":"SomeFutureEvent","session_id":"sess1234"}`,
	} {
		capture(t, evJSON, func() int { return CheckInbox(nil) })
		if countInbox(p, "bob") != 1 {
			t.Fatalf("event %q must NOT consume", evJSON)
		}
	}
	// the real prompt delivers
	out, _ := capture(t, ev("sess1234", ""), func() int { return CheckInbox(nil) })
	if !strings.Contains(out, "precieux") || countInbox(p, "bob") != 0 {
		t.Fatal("UserPromptSubmit must deliver and consume")
	}
	// the delivery journal recorded the consuming run
	b, err := os.ReadFile(filepath.Join(p.State(), "delivery.log"))
	if err != nil || !strings.Contains(string(b), `"sid":"sess1234"`) || !strings.Contains(string(b), "msg-") {
		t.Errorf("delivery.log must record who consumed what: %v %s", err, b)
	}
	// A non-consuming pass must NAME what it showed, not just count it: the
	// 26/07 delivery survey could not tell which messages a SessionStart had
	// put on screen and had to approximate them by age.
	for _, line := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		var e struct {
			Consume     bool     `json:"consume"`
			Rendered    int      `json:"rendered"`
			Consumed    []string `json:"consumed"`
			RenderedIDs []string `json:"rendered_ids"`
		}
		if json.Unmarshal([]byte(line), &e) != nil {
			t.Fatalf("delivery.log line is not JSON: %s", line)
		}
		if e.Consume {
			// consumed[] already names them — no redundant field
			if e.RenderedIDs != nil {
				t.Errorf("consuming run must not duplicate ids: %s", line)
			}
			continue
		}
		if len(e.RenderedIDs) != e.Rendered {
			t.Errorf("non-consuming run must name its %d rendered message(s): %s", e.Rendered, line)
		}
	}
}

// --- priority flag ------------------------------------------------------------

// captureStderr swaps os.Stderr for the duration of fn (stdout/stdin untouched).
func captureStderr(t *testing.T, fn func() int) (string, int) {
	t.Helper()
	old := os.Stderr
	defer func() { os.Stderr = old }()
	r, w, _ := os.Pipe()
	os.Stderr = w
	done := make(chan string, 1)
	go func() { b, _ := io.ReadAll(r); done <- string(b) }()
	code := fn()
	w.Close()
	out := <-done
	return out, code
}

// inboxContains reports whether any pending message of peer contains want.
func inboxContains(t *testing.T, p store.Paths, peer, want string) bool {
	t.Helper()
	entries, _ := os.ReadDir(p.Inbox(peer))
	for _, e := range entries {
		if !isMsg(e.Name()) {
			continue
		}
		b, _ := os.ReadFile(filepath.Join(p.Inbox(peer), e.Name()))
		if strings.Contains(string(b), want) {
			return true
		}
	}
	return false
}

func TestSendPriorityFlag(t *testing.T) {
	p := sandbox(t)
	initPeer(t, "alice")
	initPeer(t, "bob")

	// -p urgent is written into the message
	if _, code := capture(t, "", func() int {
		return Send([]string{"-f", "alice", "-p", "urgent", "bob", "fire"})
	}); code != 0 {
		t.Fatalf("send -p urgent exit %d", code)
	}
	if !inboxContains(t, p, "bob", `"priority":"urgent"`) {
		t.Error("-p urgent must set priority:urgent in the message")
	}

	// -p normal is accepted (explicit default)
	if _, code := capture(t, "", func() int {
		return Send([]string{"-f", "alice", "-p", "normal", "bob", "calm"})
	}); code != 0 {
		t.Error("send -p normal must be accepted")
	}

	// anything else is a usage error, nothing written
	before := countInbox(p, "bob")
	if _, code := capture(t, "", func() int {
		return Send([]string{"-f", "alice", "-p", "high", "bob", "nope"})
	}); code != 1 {
		t.Error("send -p high must exit 1 (usage error)")
	}
	if _, code := capture(t, "", func() int {
		return Send([]string{"-f", "alice", "--priority", "bob", "nope"})
	}); code != 1 {
		t.Error("--priority swallowing the peer as its value must fail, not send")
	}
	if countInbox(p, "bob") != before {
		t.Error("a refused -p value must not write a message")
	}
}

func TestBroadcastPriorityFlag(t *testing.T) {
	p := sandbox(t)
	initPeer(t, "alice")
	initPeer(t, "bob")
	initPeer(t, "carol")
	if _, code := capture(t, "", func() int {
		return Broadcast([]string{"-f", "alice", "-p", "urgent", "all hands"})
	}); code != 0 {
		t.Fatal("broadcast -p urgent must succeed")
	}
	for _, peer := range []string{"bob", "carol"} {
		if !inboxContains(t, p, peer, `"priority":"urgent"`) {
			t.Errorf("broadcast -p urgent must reach %s as urgent", peer)
		}
	}
	if _, code := capture(t, "", func() int {
		return Broadcast([]string{"-f", "alice", "-p", "asap", "x"})
	}); code != 1 {
		t.Error("broadcast -p asap must exit 1")
	}
}

func TestSpoolDepositUrgentPrioritySurvivesParse(t *testing.T) {
	p := sandbox(t)
	initPeer(t, "bob")
	initPeer(t, "remote-agent")
	_, code := spoolDep(t, "remote-agent",
		`{"id":"msg-7-ee","from":"remote-agent","to":"bob","content":"now","priority":"urgent"}`)
	if code != 0 {
		t.Fatalf("urgent deposit must succeed, got %d", code)
	}
	b, err := os.ReadFile(filepath.Join(p.Inbox("bob"), "msg-7-ee.json"))
	if err != nil {
		t.Fatalf("deposited message unreadable: %v", err)
	}
	m, err := msg.Parse(b)
	if err != nil {
		t.Fatalf("deposited message must stay parseable: %v", err)
	}
	if m.Priority != "urgent" {
		t.Errorf("priority must survive deposit+parse, got %q", m.Priority)
	}
}

// --- pair circuit breaker -----------------------------------------------------

// breakerEnv shrinks the thresholds and disables the dedup window so repeated
// test sends hit the breaker, not the anti-duplicate ledger.
func breakerEnv(t *testing.T, soft, hard int) {
	t.Helper()
	t.Setenv("WHISPER_DUP_WINDOW", "0")
	t.Setenv("WHISPER_PAIR_SOFT", strconv.Itoa(soft))
	t.Setenv("WHISPER_PAIR_HARD", strconv.Itoa(hard))
	t.Setenv("WHISPER_PAIR_WINDOW", "600")
}

func pairSend(t *testing.T, from, to, content string) (string, int) {
	t.Helper()
	var stderr string
	var code int
	capture(t, "", func() int {
		stderr, code = captureStderr(t, func() int {
			return Send([]string{"-f", from, to, content})
		})
		return code
	})
	return stderr, code
}

func TestPairBreakerSoftWarnsHardRefuses(t *testing.T) {
	p := sandbox(t)
	initPeer(t, "alice")
	initPeer(t, "bob")
	initPeer(t, "carol")
	breakerEnv(t, 2, 4)

	// sends 1-2 (0 and 1 prior in window): silent. Directions alternate — the
	// pair is UNORDERED, a ping-pong loop counts on one window.
	if errOut, code := pairSend(t, "alice", "bob", "m1"); code != 0 || strings.Contains(errOut, "possible loop") {
		t.Fatalf("send 1 must pass silently: code=%d err=%q", code, errOut)
	}
	if errOut, code := pairSend(t, "bob", "alice", "m2"); code != 0 || strings.Contains(errOut, "possible loop") {
		t.Fatalf("send 2 must pass silently: code=%d err=%q", code, errOut)
	}
	// sends 3-4 (2 and 3 prior ≥ soft): delivered, loud warning
	for i, dir := range []struct{ from, to string }{{"alice", "bob"}, {"bob", "alice"}} {
		errOut, code := pairSend(t, dir.from, dir.to, "m"+strconv.Itoa(3+i))
		if code != 0 {
			t.Fatalf("soft-zone send %d must still be delivered, got exit %d", 3+i, code)
		}
		if !strings.Contains(errOut, "possible loop") || !strings.Contains(errOut, "LLM agent") {
			t.Errorf("soft-zone send %d must warn an LLM sender loudly, got %q", 3+i, errOut)
		}
	}
	// send 5 (4 prior ≥ hard): REFUSED + sentinel
	errOut, code := pairSend(t, "alice", "bob", "m5")
	if code != 1 {
		t.Fatalf("hard-zone send must be refused (exit 1), got %d", code)
	}
	if !strings.Contains(errOut, "REFUSED") || !strings.Contains(errOut, "human") {
		t.Errorf("refusal must tell the sender to report to a human, got %q", errOut)
	}
	if inboxContains(t, p, "bob", "m5") {
		t.Error("refused send must not write a message")
	}
	sentinel := filepath.Join(p.Warnings(), "pair-flood-alice-bob.warn")
	b, err := os.ReadFile(sentinel)
	if err != nil {
		t.Fatalf("hard refusal must write pair-flood-alice-bob.warn: %v", err)
	}
	for _, want := range []string{`"pair":"alice|bob"`, `"count":4`, `"window":600`} {
		if !strings.Contains(string(b), want) {
			t.Errorf("sentinel payload missing %s: %s", want, b)
		}
	}

	// other pairs are unaffected
	if _, code := pairSend(t, "alice", "carol", "hello carol"); code != 0 {
		t.Error("an unrelated pair must not be blocked")
	}
	// broadcast counts per-recipient pair: alice→bob still blocked, alice→carol delivered
	carolBefore, bobBefore := countInbox(p, "carol"), countInbox(p, "bob")
	capture(t, "", func() int {
		_, c := captureStderr(t, func() int { return Broadcast([]string{"-f", "alice", "bcast"}) })
		return c
	})
	if countInbox(p, "bob") != bobBefore {
		t.Error("broadcast must not bypass the breaker on the flooded pair")
	}
	if countInbox(p, "carol") != carolBefore+1 {
		t.Error("broadcast must still reach unflooded pairs")
	}
}

func TestPairBreakerWindowSlidesAndSentinelClears(t *testing.T) {
	p := sandbox(t)
	initPeer(t, "alice")
	initPeer(t, "bob")
	breakerEnv(t, 2, 3)

	for i := 0; i < 3; i++ {
		if _, code := pairSend(t, "alice", "bob", "w"+strconv.Itoa(i)); code != 0 {
			t.Fatalf("send %d under hard limit must pass, got %d", i, code)
		}
	}
	if _, code := pairSend(t, "alice", "bob", "w-over"); code != 1 {
		t.Fatal("4th send must trip the hard limit")
	}
	sentinel := filepath.Join(p.Warnings(), "pair-flood-alice-bob.warn")
	if !fileExists(sentinel) {
		t.Fatal("tripped breaker must leave a pair-flood sentinel")
	}

	// Slide the window: age every ledger entry past WHISPER_PAIR_WINDOW.
	raw, err := os.ReadFile(p.PairLedger())
	if err != nil {
		t.Fatalf("pair ledger must exist: %v", err)
	}
	var l struct {
		Entries []struct {
			TS   int64  `json:"ts"`
			Pair string `json:"pair"`
		} `json:"entries"`
	}
	if err := json.Unmarshal(raw, &l); err != nil {
		t.Fatalf("pair ledger must be valid JSON: %v", err)
	}
	old := time.Now().Unix() - 700
	for i := range l.Entries {
		l.Entries[i].TS = old
	}
	b, _ := json.Marshal(l)
	if err := os.WriteFile(p.PairLedger(), b, 0o600); err != nil {
		t.Fatal(err)
	}

	// Window drained: the send passes, the resolved sentinel is auto-cleared,
	// and the stale entries were pruned on read.
	errOut, code := pairSend(t, "alice", "bob", "after-drain")
	if code != 0 || strings.Contains(errOut, "possible loop") {
		t.Fatalf("post-drain send must pass silently: code=%d err=%q", code, errOut)
	}
	if fileExists(sentinel) {
		t.Error("a send back under the soft threshold must clear the pair-flood sentinel")
	}
	raw, _ = os.ReadFile(p.PairLedger())
	if strings.Count(string(raw), `"pair"`) != 1 {
		t.Errorf("stale entries must be pruned as the ledger is read: %s", raw)
	}
}

func TestPairBreakerCorruptLedgerFailsOpen(t *testing.T) {
	p := sandbox(t)
	initPeer(t, "alice")
	initPeer(t, "bob")
	breakerEnv(t, 2, 3)
	if err := os.MkdirAll(p.State(), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p.PairLedger(), []byte("{corrupt"), 0o600); err != nil {
		t.Fatal(err)
	}
	// a bookkeeping bug must never lose a legitimate send
	if _, code := pairSend(t, "alice", "bob", "still-goes"); code != 0 {
		t.Fatal("corrupt ledger must fail-open: the send goes through")
	}
	if !inboxContains(t, p, "bob", "still-goes") {
		t.Error("message must be delivered despite the corrupt ledger")
	}
	raw, err := os.ReadFile(p.PairLedger())
	if err != nil || !strings.Contains(string(raw), `"entries"`) {
		t.Errorf("corrupt ledger must be rewritten fresh: %v %s", err, raw)
	}
	// the rebuilt ledger enforces again: flood it and expect a refusal
	for i := 0; i < 3; i++ {
		pairSend(t, "alice", "bob", "f"+strconv.Itoa(i))
	}
	if _, code := pairSend(t, "alice", "bob", "over"); code != 1 {
		t.Error("the check must resume on the rebuilt ledger (fail-open is for reading only)")
	}
}

// --- unrouted / unrouted-pending sentinel lifecycle ---------------------------

func TestUnroutedPendingClearedOnClaim(t *testing.T) {
	p := sandbox(t)
	initPeer(t, "alice")
	proj := initPeer(t, "bob")
	t.Chdir(proj)
	capture(t, "", func() int { return Send([]string{"-f", "alice", "-s", "SEO", "bob", "pending-then-claimed"}) })

	// a consuming session that does NOT carry the title observes that nobody
	// live does → unrouted-pending sentinel appears
	capture(t, ev("sessDEV12", "DEV"), func() int { return CheckInbox(nil) })
	warns, _ := filepath.Glob(filepath.Join(p.Warnings(), "unrouted-pending-*.warn"))
	if len(warns) != 1 {
		t.Fatalf("an unroutable title must raise unrouted-pending, found %d", len(warns))
	}

	// the matching session shows up and claims → sentinel cleared
	out, _ := capture(t, ev("sessSEO12", "SEO"), func() int { return CheckInbox(nil) })
	if !strings.Contains(out, "pending-then-claimed") {
		t.Fatal("matching session must receive the message")
	}
	warns, _ = filepath.Glob(filepath.Join(p.Warnings(), "unrouted-pending-*.warn"))
	if len(warns) != 0 {
		t.Error("a claimed message must clear its unrouted-pending sentinel")
	}
}

func TestUnroutedPendingClearedOnReidentification(t *testing.T) {
	p := sandbox(t)
	initPeer(t, "alice")
	proj := initPeer(t, "bob")
	t.Chdir(proj)
	// session lives as "Old", then renames to "New" (rename observed now)
	capture(t, ev("sessRENB1", "Old"), func() int { return CheckInbox(nil) })
	capture(t, ev("sessRENB1", "New"), func() int { return CheckInbox(nil) })

	// a message targeting "Old" whose mtime predates the rename observation
	capture(t, "", func() int { return Send([]string{"-f", "alice", "-s", "Old", "bob", "pre-rename-pending"}) })
	entries, _ := os.ReadDir(p.Inbox("bob"))
	f := filepath.Join(p.Inbox("bob"), entries[0].Name())
	past := time.Now().Add(-time.Hour)
	_ = os.Chtimes(f, past, past)

	// an unrelated session sees no live "Old" → pending sentinel raised
	capture(t, ev("sessOTHER1", "X"), func() int { return CheckInbox(nil) })
	warns, _ := filepath.Glob(filepath.Join(p.Warnings(), "unrouted-pending-*.warn"))
	if len(warns) != 1 {
		t.Fatalf("expected one unrouted-pending sentinel, found %d", len(warns))
	}

	// the renamed session re-identifies and claims → sentinel cleared
	out, _ := capture(t, ev("sessRENB1", "New"), func() int { return CheckInbox(nil) })
	if !strings.Contains(out, "pre-rename-pending") {
		t.Fatal("re-identification must deliver the pre-rename message")
	}
	warns, _ = filepath.Glob(filepath.Join(p.Warnings(), "unrouted-pending-*.warn"))
	if len(warns) != 0 {
		t.Error("a re-identified claim must clear the unrouted-pending sentinel")
	}
}

func TestUnroutedPendingClearedOnEscalation(t *testing.T) {
	p := sandbox(t)
	initPeer(t, "alice")
	proj := initPeer(t, "bob")
	t.Chdir(proj)
	t.Setenv("WHISPER_ESCALATE_MODE", "metadata")
	capture(t, "", func() int { return Send([]string{"-f", "alice", "-s", "Ghost", "bob", "will-escalate"}) })

	// pending state first (nobody carries "Ghost")
	capture(t, ev("sessWAIT1", "Other"), func() int { return CheckInbox(nil) })
	warns, _ := filepath.Glob(filepath.Join(p.Warnings(), "unrouted-pending-*.warn"))
	if len(warns) != 1 {
		t.Fatalf("expected one unrouted-pending sentinel, found %d", len(warns))
	}

	// then the timeout passes and the message escalates
	t.Setenv("WHISPER_ROUTE_TIMEOUT", "0")
	entries, _ := os.ReadDir(p.Inbox("bob"))
	old := time.Now().Add(-time.Minute)
	_ = os.Chtimes(filepath.Join(p.Inbox("bob"), entries[0].Name()), old, old)
	out, _ := capture(t, ev("sessWAIT1", "Other"), func() int { return CheckInbox(nil) })
	if !strings.Contains(out, "undelivered") {
		t.Fatal("escalation banner expected")
	}
	warns, _ = filepath.Glob(filepath.Join(p.Warnings(), "unrouted-pending-*.warn"))
	if len(warns) != 0 {
		t.Error("escalation must clear the unrouted-pending sentinel")
	}
	warns, _ = filepath.Glob(filepath.Join(p.Warnings(), "unrouted-*.warn"))
	if len(warns) != 0 {
		t.Error("a rendered+journaled escalation must clear its unrouted sentinel too")
	}
}

// --- who is speaking, and who is being answered -------------------------------

func TestSendFillsSenderIdentity(t *testing.T) {
	p := sandbox(t)
	initPeer(t, "alice")
	proj := initPeer(t, "bob")
	t.Chdir(proj)

	// Outside any session (plain CLI, cron, a script): nothing to say, so
	// nothing is said — an invented identity would auto-route replies into a
	// conversation that never asked.
	if _, code := sendCap(t, "-f", "bob", "alice", "from the cli"); code != 0 {
		t.Fatalf("cli send must succeed, got %d", code)
	}
	if m := onlyMsg(t, p, "alice"); m.FromSessionID != "" || m.FromSession != "" {
		t.Errorf("no session in the environment must leave both fields absent, got %q/%q", m.FromSessionID, m.FromSession)
	}
	drainInbox(t, p, "alice")

	// A titled session: id AND title, with no flag involved.
	t.Setenv("CLAUDE_CODE_SESSION_ID", "sessBOB01")
	capture(t, ev("sessBOB01", "Refacto auth"), func() int { return CheckInbox(nil) }) // hook records the title
	sendCap(t, "-f", "bob", "alice", "from a titled session")
	m := onlyMsg(t, p, "alice")
	if m.FromSessionID != "sessBOB01" || m.FromSession != "Refacto auth" {
		t.Errorf("sender identity must be filled by default, got %q/%q", m.FromSessionID, m.FromSession)
	}
	drainInbox(t, p, "alice")

	// An untitled session signs with the name whisper generated for it, so the
	// reader can answer it by name; the id is always there too.
	t.Setenv("CLAUDE_CODE_SESSION_ID", "sessBOB02")
	capture(t, ev("sessBOB02", ""), func() int { return CheckInbox(nil) })
	sendCap(t, "-f", "bob", "alice", "from an untitled session")
	m = onlyMsg(t, p, "alice")
	if m.FromSessionID != "sessBOB02" || !strings.HasPrefix(m.FromSession, "~") {
		t.Errorf("untitled session: id and generated name expected, got %q/%q", m.FromSessionID, m.FromSession)
	}
	drainInbox(t, p, "alice")

	// A malformed environment value is not an identity, and must not fail a send.
	t.Setenv("CLAUDE_CODE_SESSION_ID", "no")
	if _, code := sendCap(t, "-f", "bob", "alice", "bogus env"); code != 0 {
		t.Errorf("an invalid session id must degrade quietly, not fail the send (exit %d)", code)
	}
	if m := onlyMsg(t, p, "alice"); m.FromSessionID != "" {
		t.Errorf("an invalid session id must not be written, got %q", m.FromSessionID)
	}
}

func TestSendReplyAutoRoutesToTheAskingSession(t *testing.T) {
	p := sandbox(t)
	aliceProj := initPeer(t, "alice")
	bobProj := initPeer(t, "bob")
	initPeer(t, "carol")
	// The asking session is RUNNING: auto-targeting requires a live process, not
	// just a heartbeat (see TestSendReplyRefusesToTargetAClosedWindow).
	fakeRegistry(t, "sessBOB01")

	// bob's session "Ask" writes to alice
	t.Chdir(bobProj)
	t.Setenv("CLAUDE_CODE_SESSION_ID", "sessBOB01")
	capture(t, ev("sessBOB01", "Ask"), func() int { return CheckInbox(nil) })
	sendCap(t, "-f", "bob", "alice", "what is the status?")
	parent := onlyMsg(t, p, "alice")
	if parent.FromSessionID != "sessBOB01" {
		t.Fatalf("precondition: the question must carry its sender session, got %q", parent.FromSessionID)
	}

	// alice reads it (the hook archives it) and answers with -r
	t.Chdir(aliceProj)
	t.Setenv("CLAUDE_CODE_SESSION_ID", "sessALI01")
	capture(t, ev("sessALI01", ""), func() int { return CheckInbox(nil) })
	errOut, code := sendCap(t, "-f", "alice", "-r", parent.ID, "bob", "status is green")
	if code != 0 {
		t.Fatalf("reply must succeed, got %d (%s)", code, errOut)
	}
	reply := onlyMsg(t, p, "bob")
	if reply.SessionID != "sessBOB01" {
		t.Errorf("a reply must be addressed to the session that asked, got %q", reply.SessionID)
	}
	if reply.Session != "" {
		t.Errorf("auto-routing must use the id, not a title that can be renamed or shared, got %q", reply.Session)
	}
	if reply.HopCount != 1 {
		t.Errorf("the same parent read must still feed the hop chain, got %d", reply.HopCount)
	}
	if !strings.Contains(errOut, "auto-addressed") {
		t.Errorf("auto-routing must be announced, not silent: %q", errOut)
	}
	drainInbox(t, p, "bob")

	// An explicit -s from the operator always wins.
	sendCap(t, "-f", "alice", "-r", parent.ID, "-s", "Ask", "bob", "explicitly targeted")
	m := onlyMsg(t, p, "bob")
	if m.SessionID != "" || m.Session != "Ask" {
		t.Errorf("explicit -s must win over the auto-target, got id=%q title=%q", m.SessionID, m.Session)
	}
	drainInbox(t, p, "bob")

	// The parent was not written by carol: its session id means nothing in
	// carol's namespace, so it must not be copied over.
	sendCap(t, "-f", "alice", "-r", parent.ID, "carol", "wrong namespace")
	if m := onlyMsg(t, p, "carol"); m.SessionID != "" {
		t.Errorf("a parent from another peer must not target this one, got %q", m.SessionID)
	}
}

func TestSendReplyTargetingUnderUncertainty(t *testing.T) {
	p := sandbox(t)
	aliceProj := initPeer(t, "alice")
	bobProj := initPeer(t, "bob")
	carolProj := initPeer(t, "carol")

	// The survivor is the only process the native registry knows about.
	fakeRegistry(t, "sessBOB99")

	// bob: the asking session is PROVABLY gone (another session of bob is live,
	// so the registry is authoritative and does not list the asker).
	t.Chdir(bobProj)
	t.Setenv("CLAUDE_CODE_SESSION_ID", "sessBOB01")
	sendCap(t, "-f", "bob", "alice", "question from a session that then died")
	fromBob := onlyMsg(t, p, "alice")
	capture(t, ev("sessBOB99", "Survivor"), func() int { return CheckInbox(nil) }) // only the survivor heartbeats

	// carol: nothing is known about its sessions (the case of a transport peer,
	// whose sessions live on the remote host).
	t.Chdir(carolProj)
	t.Setenv("CLAUDE_CODE_SESSION_ID", "sessCAR01")
	sendCap(t, "-f", "carol", "alice", "question from an unknown session")
	fromCarol := onlyMsg2(t, p, "alice", fromBob.ID)

	t.Chdir(aliceProj)
	t.Setenv("CLAUDE_CODE_SESSION_ID", "sessALI01")
	errOut, _ := sendCap(t, "-f", "alice", "-r", fromBob.ID, "bob", "answer to a dead session")
	if m := onlyMsg(t, p, "bob"); m.SessionID != "" {
		t.Errorf("a session proven gone must not be targeted (that would turn an immediate delivery into an 8h wait), got %q", m.SessionID)
	}
	if !strings.Contains(errOut, "no longer running") {
		t.Errorf("the downgrade to peer-level must be said out loud: %q", errOut)
	}
	sendCap(t, "-f", "alice", "-r", fromCarol.ID, "carol", "answer to an unknown session")
	if m := onlyMsg(t, p, "carol"); m.SessionID != "sessCAR01" {
		t.Errorf("a peer whose sessions are not observable here (transport) keeps its target — no local evidence can ever exist, and only the remote can adjudicate; got %q", m.SessionID)
	}
}

// onlyMsg2 parses the single message pending for peer OTHER than excludeID.
func onlyMsg2(t *testing.T, p store.Paths, peer, excludeID string) *msg.Message {
	t.Helper()
	entries, _ := os.ReadDir(p.Inbox(peer))
	var found *msg.Message
	for _, e := range entries {
		if !isMsg(e.Name()) || strings.HasPrefix(e.Name(), excludeID) {
			continue
		}
		b, _ := os.ReadFile(filepath.Join(p.Inbox(peer), e.Name()))
		m, err := msg.Parse(b)
		if err != nil {
			t.Fatalf("parse %s: %v", e.Name(), err)
		}
		if found != nil {
			t.Fatalf("want exactly 1 message besides %s", excludeID)
		}
		found = m
	}
	if found == nil {
		t.Fatalf("no message besides %s pending for %s", excludeID, peer)
	}
	return found
}

// --- dedup ledger v2 ----------------------------------------------------------

func TestSendDedupCoversRoutingAndRefusesLoudly(t *testing.T) {
	p := sandbox(t)
	initPeer(t, "alice")
	initPeer(t, "bob")

	// Same text aimed at two DIFFERENT sessions of one peer: two distinct
	// messages. The v1 key ignored the routing, so the second was silently
	// dropped — observed live 26/07/2026.
	if _, code := sendCap(t, "-f", "alice", "-s", "One", "bob", "deploy now"); code != 0 {
		t.Fatalf("first targeted send must succeed, got %d", code)
	}
	if _, code := sendCap(t, "-f", "alice", "-s", "Two", "bob", "deploy now"); code != 0 {
		t.Fatalf("a different session target is not a duplicate, got exit %d", code)
	}
	if n := countInbox(p, "bob"); n != 2 {
		t.Fatalf("both targeted sends must be queued, got %d", n)
	}

	// Same text, same target, inside the window → refused, and loudly.
	errOut, code := sendCap(t, "-f", "alice", "-s", "Two", "bob", "deploy now")
	if code == 0 {
		t.Error("a refused duplicate must exit non-zero: the caller has to know nothing was queued")
	}
	if !strings.Contains(errOut, "REFUSED") {
		t.Errorf("the refusal must be explicit on stderr, got %q", errOut)
	}
	if n := countInbox(p, "bob"); n != 2 {
		t.Errorf("a refused send must queue nothing, got %d", n)
	}
	sentinel := filepath.Join(p.Warnings(), "send-duplicate-alice-bob.warn")
	b, err := os.ReadFile(sentinel)
	if err != nil {
		t.Fatalf("a refused duplicate must leave a sentinel: %v", err)
	}
	if !strings.Contains(string(b), `"to":"bob"`) || !strings.Contains(string(b), "title:Two") {
		t.Errorf("the sentinel must name the pair and the routing target: %s", b)
	}

	// Priority is part of the key: escalating the same text is a new message.
	if _, code := sendCap(t, "-f", "alice", "-s", "Two", "-p", "urgent", "bob", "deploy now"); code != 0 {
		t.Errorf("an urgent re-send of the same text must not be swallowed, got %d", code)
	}
	// …and an accepted send on the pair resolves the refusal condition.
	if fileExists(sentinel) {
		t.Error("an accepted send must clear the send-duplicate sentinel")
	}
	// So is the parent: two answers with the same words to two questions.
	if _, code := sendCap(t, "-f", "alice", "-s", "Two", "-r", "msg-1-aa", "bob", "deploy now"); code != 0 {
		t.Errorf("a different parent is not a duplicate, got %d", code)
	}
}

// --- ambiguous target advisory ------------------------------------------------

func TestSendWarnsWhenTheRecipientRunsSeveralSessions(t *testing.T) {
	p := sandbox(t)
	initPeer(t, "alice")
	bobProj := initPeer(t, "bob")
	carolProj := initPeer(t, "carol")
	// Both of bob's conversations are open, and carol's single one too: the
	// advisory counts windows that can still consume, not heartbeats.
	fakeRegistry(t, "sessBOB01", "sessBOB02", "sessCAR01")

	t.Chdir(bobProj)
	capture(t, ev("sessBOB01", "Refacto"), func() int { return CheckInbox(nil) })
	capture(t, ev("sessBOB02", ""), func() int { return CheckInbox(nil) })

	errOut, code := sendCap(t, "-f", "alice", "bob", "who reads this?")
	if code != 0 {
		t.Fatalf("the advisory must not block the send, got %d", code)
	}
	if n := countInbox(p, "bob"); n != 1 {
		t.Fatalf("the message must still be delivered, got %d", n)
	}
	for _, want := range []string{"2 live sessions", `"Refacto"`, "-s", "untitled"} {
		if !strings.Contains(errOut, want) {
			t.Errorf("the ambiguity advisory must mention %q, got %q", want, errOut)
		}
	}

	// One live session is not ambiguous: no noise.
	t.Chdir(carolProj)
	capture(t, ev("sessCAR01", "Solo"), func() int { return CheckInbox(nil) })
	errOut, _ = sendCap(t, "-f", "alice", "carol", "single reader")
	if strings.Contains(errOut, "live sessions") {
		t.Errorf("a single-session peer must not trigger the advisory, got %q", errOut)
	}
}

// --- broadcast ----------------------------------------------------------------

func TestBroadcastPartialIsLoudNotCountedAsSent(t *testing.T) {
	p := sandbox(t)
	initPeer(t, "alice")
	initPeer(t, "bob")
	initPeer(t, "carol")

	// bob already received this exact text: its leg of the broadcast is refused.
	if _, code := sendCap(t, "-f", "alice", "bob", "all hands"); code != 0 {
		t.Fatalf("precondition send failed: %d", code)
	}
	var out string
	var code int
	out, _ = capture(t, "", func() int {
		_, code = captureStderr(t, func() int { return Broadcast([]string{"-f", "alice", "all hands"}) })
		return code
	})
	if code == 0 {
		t.Error("a partial broadcast must exit non-zero — a refusal used to be counted as a success")
	}
	if !strings.Contains(out, "1 peer(s), 1 NOT reached") {
		t.Errorf("the count must exclude refusals and name them, got %q", out)
	}
	if countInbox(p, "bob") != 1 || countInbox(p, "carol") != 1 {
		t.Errorf("bob must stay at 1 (refused) and carol receive 1, got %d/%d", countInbox(p, "bob"), countInbox(p, "carol"))
	}
}

func TestBroadcastDoesNotDropSessionFlags(t *testing.T) {
	p := sandbox(t)
	initPeer(t, "alice")
	initPeer(t, "bob")
	initPeer(t, "carol")

	// A single-session title cannot be broadcast — it used to be parsed and then
	// silently dropped, so the sender believed it had targeted a conversation.
	errOut, code := captureStderr(t, func() int {
		return Broadcast([]string{"-f", "alice", "-s", "Refacto", "targeted broadcast"})
	})
	if code != 1 {
		t.Errorf("-s <title> on a broadcast must be refused, got %d", code)
	}
	if !strings.Contains(errOut, "-s '*'") {
		t.Errorf("the refusal must point at the working alternatives, got %q", errOut)
	}
	if countInbox(p, "bob") != 0 {
		t.Error("a refused broadcast must send nothing")
	}
	// -r likewise: a hop chain follows one conversation.
	if _, code := captureStderr(t, func() int {
		return Broadcast([]string{"-f", "alice", "-r", "msg-1-aa", "x"})
	}); code != 1 {
		t.Errorf("-r on a broadcast must be refused, got %d", code)
	}
	// '*' is the one session target that composes with a broadcast, and it must
	// reach every peer WITH the target intact.
	if _, code := capture(t, "", func() int {
		return Broadcast([]string{"-f", "alice", "-s", "*", "every session please"})
	}); code != 0 {
		t.Fatalf("broadcast -s '*' must succeed, got %d", code)
	}
	for _, peer := range []string{"bob", "carol"} {
		if !inboxContains(t, p, peer, `"session":"*"`) {
			t.Errorf("broadcast -s '*' must keep the target for %s", peer)
		}
	}
}

// --- spool deposit: the identity fields arrive from the network ---------------

func TestSpoolDepositSenderIdentityValidation(t *testing.T) {
	p := sandbox(t)
	bobProj := initPeer(t, "bob")
	initPeer(t, "remote-agent")
	// The routing advisory judges the target on a live process, not on its
	// heartbeat: pin the native registry so the suite does not depend on which
	// conversations happen to be open on the machine running it.
	fakeRegistry(t, "sessBOB01")

	for name, payload := range map[string]string{
		"short from_session_id":     `{"id":"msg-1-aa","from":"remote-agent","to":"bob","content":"x","from_session_id":"no"}`,
		"traversal in session_id":   `{"id":"msg-1-ab","from":"remote-agent","to":"bob","content":"x","session_id":"../../etc"}`,
		"control chars in title":    `{"id":"msg-1-ac","from":"remote-agent","to":"bob","content":"x","from_session":"evil\ntitle"}`,
		"reserved token as a title": `{"id":"msg-1-ad","from":"remote-agent","to":"bob","content":"x","from_session":"*"}`,
	} {
		if _, code := spoolDep(t, "remote-agent", payload); code != 1 {
			t.Errorf("%s must be refused at deposit", name)
		}
	}
	if countInbox(p, "bob") != 0 {
		t.Fatal("no refused deposit may be written")
	}

	// Well-formed identity fields are accepted and survive verbatim, with a
	// routing advisory for a session id nobody here carries.
	out, code := spoolDep(t, "remote-agent",
		`{"id":"msg-2-bb","from":"remote-agent","to":"bob","content":"x","session_id":"sessBOB01","from_session_id":"sessREM01","from_session":"Remote work"}`)
	if code != 0 || !strings.Contains(out, "deposited") {
		t.Fatalf("valid identity fields must be accepted, got code=%d %q", code, out)
	}
	if !strings.Contains(out, "warning") || !strings.Contains(out, "session_id") {
		t.Errorf("an unknown session_id target must be advised, got %q", out)
	}
	b, err := os.ReadFile(filepath.Join(p.Inbox("bob"), "msg-2-bb.json"))
	if err != nil {
		t.Fatalf("deposited message unreadable: %v", err)
	}
	m, err := msg.Parse(b)
	if err != nil {
		t.Fatalf("deposited message must stay parseable: %v", err)
	}
	if m.SessionID != "sessBOB01" || m.FromSessionID != "sessREM01" || m.FromSession != "Remote work" {
		t.Errorf("identity fields must survive the deposit: %+v", m)
	}

	// Once that session is live here, the advisory goes away (the target is real).
	t.Chdir(bobProj)
	capture(t, ev("sessBOB01", ""), func() int { return CheckInbox(nil) })
	out, code = spoolDep(t, "remote-agent",
		`{"id":"msg-3-cc","from":"remote-agent","to":"bob","content":"y","session_id":"sessBOB01"}`)
	if code != 0 || strings.Contains(out, "warning") {
		t.Errorf("a live session id target must not be flagged, got code=%d %q", code, out)
	}
}

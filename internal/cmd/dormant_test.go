package cmd

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/druide67/claude-whisper/internal/msg"
	"github.com/druide67/claude-whisper/internal/multi"
	"github.com/druide67/claude-whisper/internal/store"
)

func setPeer(t *testing.T, p store.Paths, id, key string, v any) {
	t.Helper()
	if err := p.UpdatePeers(func(pf *store.PeersFile) { pf.Peers[id][key] = v }); err != nil {
		t.Fatal(err)
	}
}

// silentFor makes a peer that never prompted look n days silent.
func silentFor(t *testing.T, p store.Paths, id string, n int) {
	t.Helper()
	setPeer(t, p, id, "last_seen", msg.FormatTimestamp(time.Now().AddDate(0, 0, -n)))
}

func runOut(t *testing.T, fn func([]string) int, args ...string) (string, int) {
	t.Helper()
	return capture(t, "", func() int { return fn(args) })
}

func prompt(t *testing.T, proj, sid string) string {
	t.Helper()
	t.Chdir(proj)
	out, _ := capture(t, ev(sid, ""), func() int { return CheckInbox(nil) })
	return out
}

func TestDormantPeerGetsOneDigest(t *testing.T) {
	p := sandbox(t)
	initPeer(t, "alice")
	bob := initPeer(t, "bob")
	initPeer(t, "carol")
	silentFor(t, p, "bob", 20)

	out, code := runOut(t, Broadcast, "-f", "alice", "-t", "rules", "new rule about commits")
	if code != 0 || !strings.Contains(out, "→ 1 peer(s)") || !strings.Contains(out, "1 dormant") {
		t.Fatalf("code=%d out=%q", code, out)
	}
	if countInbox(p, "bob") != 0 || len(msgFiles(p.Dormant("bob"))) != 1 || countInbox(p, "carol") != 1 {
		t.Fatal("the announcement must wait beside the dormant inbox, and reach the active one")
	}
	out, code = runOut(t, Send, "-f", "alice", "bob", "a question for you")
	if code != 0 || !strings.Contains(out, "dormant") || countInbox(p, "bob") != 1 {
		t.Fatalf("direct mail must reach the inbox and say so: code=%d out=%q", code, out)
	}

	// A session start consumes nothing.
	t.Chdir(bob)
	capture(t, `{"hook_event_name":"SessionStart","session_id":"sessBOB01"}`, func() int { return CheckInbox(nil) })
	if len(msgFiles(p.Dormant("bob"))) != 1 {
		t.Fatal("SessionStart must leave the announcements aside")
	}

	out = prompt(t, bob, "sessBOB01")
	for _, want := range []string{"1 announcement(s)", "new rule about commits", "a question for you", "1 message(s)"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in %q", want, out)
		}
	}
	if len(msgFiles(p.Dormant("bob"))) != 0 || len(msgFiles(p.Archive())) != 2 {
		t.Error("the digest must archive what it lists")
	}
	if out = prompt(t, bob, "sessBOB01"); out != "" {
		t.Errorf("one digest only, got %q", out)
	}
	runOut(t, Broadcast, "-f", "alice", "back to normal")
	if countInbox(p, "bob") != 1 {
		t.Error("a peer that prompted again is no longer dormant")
	}
}

func TestDigestIsBoundedAndSurvivesClean(t *testing.T) {
	p := sandbox(t)
	bob := initPeer(t, "bob")
	old := time.Now().AddDate(0, 0, -30)
	for i := 0; i < 50; i++ {
		f := putMsg(t, p.Dormant("bob"), &msg.Message{
			ID: fmt.Sprintf("msg-17000000%02d-aaaa", i), From: "alice", To: "bob", Broadcast: true,
			Timestamp: msg.FormatTimestamp(old.Add(time.Duration(i) * time.Minute)),
			Content:   fmt.Sprintf("rule-%02d ", i) + strings.Repeat("é", 2000),
		})
		if err := os.Chtimes(f, old, old); err != nil {
			t.Fatal(err)
		}
	}
	out := prompt(t, bob, "sessBOB01")
	if len(out) >= 10000 || !strings.Contains(out, "30 older") || !strings.Contains(out, "rule-49") || strings.Contains(out, "rule-29") {
		t.Fatalf("digest not bounded to the latest ones (%d bytes)", len(out))
	}
	runOut(t, Clean, "7")
	if n := len(msgFiles(p.Archive())); n != 50 {
		t.Errorf("clean deleted announcements the digest just pointed at: %d left", n)
	}
}

func TestDormancyExemptions(t *testing.T) {
	p := sandbox(t)
	now := time.Now()
	old := msg.FormatTimestamp(now.AddDate(0, 0, -40))
	for name, c := range map[string]struct {
		e    map[string]any
		want bool
	}{
		"silent":    {map[string]any{"last_seen": old}, true},
		"recent":    {map[string]any{"last_seen": msg.FormatTimestamp(now.AddDate(0, 0, -13))}, false},
		"remote":    {map[string]any{"last_seen": old, "transport": map[string]any{"type": "x"}}, false},
		"no date":   {map[string]any{}, false},
		"bad date":  {map[string]any{"last_seen": "yesterday"}, false},
		"nil entry": {nil, false},
	} {
		if _, got := dormantFor(p, "bob", c.e, now); got != c.want {
			t.Errorf("%s: dormant=%v, want %v", name, got, c.want)
		}
	}
	silent := map[string]any{"last_seen": old}
	if err := setFlags(p, "bob", "pin"); err != nil {
		t.Fatal(err)
	}
	if _, got := dormantFor(p, "bob", silent, now); got {
		t.Error("a pinned peer never goes dormant")
	}
	_ = setFlags(p, "bob", "unpin")
	// An editor refreshed last_seen; the last prompt is what counts.
	ms := multi.Load(p.MultiState("bob"))
	ms.Heartbeat("sessBOB01", "", now.AddDate(0, 0, -30).Unix())
	_ = multi.Save(p.MultiState("bob"), ms)
	if days, got := dormantFor(p, "bob", map[string]any{"last_seen": msg.FormatTimestamp(now)}, now); !got || days != 30 {
		t.Errorf("last prompt 30 days ago: dormant=%v days=%d", got, days)
	}
	t.Setenv("WHISPER_DORMANT_DAYS", "0")
	if _, got := dormantFor(p, "bob", map[string]any{"last_seen": old}, now); got {
		t.Error("0 turns dormancy off")
	}
}

func TestAnnouncementPastItsEndDateIsArchivedUnread(t *testing.T) {
	p := sandbox(t)
	initPeer(t, "alice")
	bob := initPeer(t, "bob")
	if _, code := runOut(t, Broadcast, "-f", "alice", "--until", "3d", "server down"); code != 0 {
		t.Fatal("broadcast --until refused")
	}
	m := onlyMsg(t, p, "bob")
	if m.Expired(time.Now()) || !m.Expired(time.Now().AddDate(0, 0, 4)) || !m.Broadcast {
		t.Fatalf("wrong end date %q or mark", m.Expires)
	}
	m.Expires = msg.FormatTimestamp(time.Now().Add(-time.Hour))
	putMsg(t, p.Inbox("bob"), m)
	if s := scanForWake(p, "bob", "sessBOB01", map[string]bool{}, &crowdCache{}); s.verdict != wakeNothing {
		t.Error("an expired announcement must not wake anyone")
	}
	out := prompt(t, bob, "sessBOB01")
	if strings.Contains(out, "server down") || !strings.Contains(out, "1 announcement(s) past their end date") {
		t.Errorf("got %q", out)
	}
	if !fileExists(filepath.Join(p.Archive(), m.ID+".json")) || countInbox(p, "bob") != 0 {
		t.Error("expired means archived, never deleted nor left pending")
	}
	m.Expires = "soon"
	if m.Expired(time.Now()) {
		t.Error("an unreadable end date must not hide a message")
	}
}

func TestParseUntil(t *testing.T) {
	now := time.Date(2030, 1, 10, 12, 0, 0, 0, time.Local)
	for v, want := range map[string]time.Time{
		"3d": now.AddDate(0, 0, 3), "12h": now.Add(12 * time.Hour),
		"2030-01-10": time.Date(2030, 1, 10, 23, 59, 59, 0, time.Local),
	} {
		if got, err := parseUntil(v, now); err != nil || !got.Equal(want) {
			t.Errorf("%s: %v %v, want %v", v, got, err, want)
		}
	}
	for _, v := range []string{"", "d", "0d", "-2d", "3", "3m", "3000000d", "9999-12-31", "2030-01-09", "tomorrow"} {
		if _, err := parseUntil(v, now); err == nil {
			t.Errorf("%q must be refused", v)
		}
	}
}

func TestReplaceRetiresOnlyMyAnnouncementsOfTheThread(t *testing.T) {
	p := sandbox(t)
	for _, id := range []string{"alice", "bob", "carol", "dave"} {
		initPeer(t, id)
	}
	silentFor(t, p, "dave", 30)
	runOut(t, Broadcast, "-f", "alice", "-t", "outage", "server down")
	runOut(t, Broadcast, "-f", "alice", "-t", "rules", "other thread")
	runOut(t, Broadcast, "-f", "carol", "-t", "outage", "other sender")
	runOut(t, Send, "-f", "alice", "-t", "outage", "bob", "direct order")

	if _, code := runOut(t, Broadcast, "-f", "alice", "--replace", "no thread"); code == 0 {
		t.Fatal("--replace without a thread must be refused")
	}
	out, code := runOut(t, Broadcast, "-f", "alice", "-t", "outage", "--replace", "server back")
	if code != 0 || !strings.Contains(out, "3 earlier") {
		t.Fatalf("code=%d out=%q", code, out)
	}
	read := func(dir string) (all string) {
		for _, f := range msgFiles(dir) {
			m, _ := peekMsg(f)
			all += m.Content + "|"
		}
		return
	}
	for _, dir := range []string{p.Inbox("bob"), p.Dormant("dave")} {
		got := read(dir)
		if strings.Contains(got, "server down") || !strings.Contains(got, "server back") ||
			!strings.Contains(got, "other thread") || !strings.Contains(got, "other sender") {
			t.Errorf("%s: %q", dir, got)
		}
	}
	if !strings.Contains(read(p.Inbox("bob")), "direct order") {
		t.Error("--replace must never retire a direct message")
	}
}

func TestSendRefusesBroadcastFlags(t *testing.T) {
	p := sandbox(t)
	initPeer(t, "bob")
	for _, a := range [][]string{{"--until", "3d"}, {"--replace"}, {"bob", "--until=3d"}} {
		if _, code := sendCap(t, append(append([]string{"-f", "alice"}, a...), "bob", "hi")...); code == 0 {
			t.Errorf("%v accepted", a)
		}
	}
	if countInbox(p, "bob") != 0 {
		t.Error("nothing may be queued")
	}
}

func TestRetiredPeerRefusesMailUntilRestored(t *testing.T) {
	p := sandbox(t)
	initPeer(t, "alice")
	bob := initPeer(t, "bob")
	setPeer(t, p, "bob", "custom", "kept")
	if out, code := runOut(t, Peer, "bob", "retire"); code != 0 || !strings.Contains(out, "retired") {
		t.Fatalf("retire: %d %q", code, out)
	}
	errOut, code := sendCap(t, "-F", "-f", "alice", "bob", "hello")
	if code == 0 || !strings.Contains(errOut, "whisper peer bob restore") {
		t.Errorf("send to a retired peer: %d %q", code, errOut)
	}
	if out, code := runOut(t, Broadcast, "-f", "alice", "news"); code != 0 || !strings.Contains(out, "→ 0 peer(s)") {
		t.Errorf("broadcast: %d %q", code, out)
	}
	if out := prompt(t, bob, "sessBOB01"); !strings.Contains(out, "RETIRED") {
		t.Errorf("a session of a retired peer must be told, got %q", out)
	}
	if out := prompt(t, bob, "sessBOB01"); out != "" {
		t.Errorf("told once, got %q", out)
	}
	runOut(t, Peer, "bob", "restore")
	if _, code := sendCap(t, "-f", "alice", "bob", "hello"); code != 0 {
		t.Error("restored: mail goes through")
	}
	runOut(t, Peer, "bob", "retire")
	if err := p.UpdatePeers(func(pf *store.PeersFile) { // an editor rewrites the whole entry
		pf.Peers["bob"] = map[string]any{"last_seen": msg.FormatTimestamp(time.Now()), "custom": "kept"}
	}); err != nil {
		t.Fatal(err)
	}
	if _, code := sendCap(t, "-f", "alice", "bob", "again"); code == 0 {
		t.Error("retired must survive a rewritten registry entry")
	}
	setPeer(t, p, "bob", "retired", true)
	runOut(t, Peer, "bob", "restore")
	pf, _ := p.ReadPeers()
	if isRetired(p, pf, "bob") {
		t.Error("restore must also clear a hand-set mark")
	}
	if pf.Peers["bob"]["custom"] != "kept" {
		t.Error("unknown fields must survive")
	}
	if _, code := runOut(t, Peer, "nobody", "retire"); code == 0 {
		t.Error("an unknown peer cannot be retired")
	}
}

func TestSpoolRefusesRetiredAndBadEndDate(t *testing.T) {
	p := sandbox(t)
	initPeer(t, "bob")
	deposit := func(m *msg.Message) int {
		b, _ := msg.Marshal(m)
		_, code := capture(t, string(b), func() int { return spoolDeposit(p, "remote") })
		return code
	}
	m := &msg.Message{ID: "msg-1700000000-aaaa", From: "remote", To: "bob", Content: "x", Expires: "soon"}
	if deposit(m) == 0 {
		t.Error("malformed expires accepted")
	}
	m.Expires = ""
	setPeer(t, p, "bob", "retired", true)
	if deposit(m) == 0 {
		t.Error("deposit to a retired peer accepted")
	}
	setPeer(t, p, "bob", "retired", false)
	m.Expires = msg.FormatTimestamp(time.Now().Add(time.Hour))
	if deposit(m) == 0 {
		t.Error("an end date on a direct message accepted")
	}
	m.Broadcast, m.Expires = true, msg.FormatTimestamp(time.Now().Add(-time.Hour))
	if deposit(m) == 0 {
		t.Error("an announcement already past its end date accepted")
	}
	m.Expires = msg.FormatTimestamp(time.Now().Add(time.Hour))
	if deposit(m) != 0 {
		t.Error("a well-formed deposit must pass")
	}
}

func TestMisplacedBroadcastFlagsAreRefused(t *testing.T) {
	p := sandbox(t)
	initPeer(t, "bob")
	for _, a := range [][]string{{"--until=3d", "x"}, {"x", "--until", "3d"}, {"x", "--replace"}, {"x", "--until=3d"}} {
		if _, code := runOut(t, Broadcast, append([]string{"-f", "alice", "-t", "o"}, a...)...); code == 0 {
			t.Errorf("%v accepted as text", a)
		}
	}
	if countInbox(p, "bob") != 0 {
		t.Error("nothing may be queued")
	}
	if _, code := runOut(t, Broadcast, "-f", "alice", "about --until 3d"); code != 0 {
		t.Error("a quoted message may mention a flag")
	}
}

func TestDigestMarksCutsAndLeavesRoom(t *testing.T) {
	p := sandbox(t)
	bob := initPeer(t, "bob")
	for i := 0; i < 25; i++ {
		putMsg(t, p.Dormant("bob"), &msg.Message{ID: fmt.Sprintf("msg-17000000%02d-aaaa", i), From: "alice", To: "bob",
			Broadcast: true, Priority: "urgent", Thread: strings.Repeat("t", 40), FromSession: strings.Repeat("s", 60),
			Content: strings.Repeat("word ", 60)})
	}
	putMsg(t, p.Inbox("bob"), &msg.Message{ID: "msg-1800000000-aaaa", From: "alice", To: "bob", Content: strings.Repeat("q", 2990)})
	out := prompt(t, bob, "sessBOB01")
	if !strings.Contains(out, "cut, 299 chars") {
		t.Error("a cut line must say so")
	}
	if len(out) > 9000 || countInbox(p, "bob") != 1 || !strings.Contains(out, "1 more message(s)") {
		t.Errorf("the message must wait for room (%d bytes, %d pending)", len(out), countInbox(p, "bob"))
	}
	if out = prompt(t, bob, "sessBOB01"); !strings.Contains(out, "qqqq") {
		t.Error("and come at the next prompt")
	}
}

func TestReplaceNeverClaimsADeliveredAnnouncement(t *testing.T) {
	p := sandbox(t)
	bob := initPeer(t, "bob")
	runOut(t, Broadcast, "-f", "alice", "-t", "o", "server down")
	old := supersedable(p, "bob", "alice", "o")
	prompt(t, bob, "sessBOB01")
	if n := retireOld(p, "bob", "alice", "o", old); len(old) != 1 || n != 0 {
		t.Errorf("listed %d, withdrew %d: it was already read", len(old), n)
	}
	if _, ok := readMsg(p, old[0]); ok || len(warnFiles(p)) != 0 {
		t.Error("a file taken since the listing is no defect")
	}

	runOut(t, Broadcast, "-f", "alice", "-t", "p", "stale")
	runOut(t, Peer, "bob", "retire")
	runOut(t, Broadcast, "-f", "alice", "-t", "p", "--replace", "fresh")
	if countInbox(p, "bob") != 0 {
		t.Error("a retired peer must not keep a superseded announcement")
	}
}

func warnFiles(p store.Paths) []string {
	m, _ := filepath.Glob(filepath.Join(p.Warnings(), "undeliverable-*"))
	return m
}

func TestStarAlreadyReadIsNotReportedUnread(t *testing.T) {
	p := sandbox(t)
	bob := initPeer(t, "bob")
	m := &msg.Message{ID: "msg-1700000000-aaaa", From: "alice", To: "bob", Session: "*", Content: "star", Broadcast: true,
		Expires: msg.FormatTimestamp(time.Now().Add(-time.Hour))}
	putMsg(t, p.Inbox("bob"), m)
	ms := multi.Load(p.MultiState("bob"))
	ms.MarkSeen(m.ID, "sessBOB01")
	_ = multi.Save(p.MultiState("bob"), ms)
	if out := prompt(t, bob, "sessBOB01"); out != "" || countInbox(p, "bob") != 0 {
		t.Errorf("read before: archive in silence, got %q", out)
	}
}

func TestSetAsideFollowsRehomeTransportAndClean(t *testing.T) {
	p := sandbox(t)
	for _, id := range []string{"bob", "bob2", "carol", "dave"} {
		initPeer(t, id)
	}
	for _, id := range []string{"bob", "carol", "dave"} {
		silentFor(t, p, id, 30)
	}
	runOut(t, Broadcast, "-f", "alice", "--until", "2d", "news")
	if out, code := runOut(t, Rehome, "bob", "bob2", "--yes"); code != 0 || len(msgFiles(p.Dormant("bob2"))) != 1 {
		t.Errorf("rehome: %d %q", code, out)
	}
	if _, code := runOut(t, Init, "carol", "--transport", "ssh"); code != 0 || countInbox(p, "carol") != 1 || len(msgFiles(p.Dormant("carol"))) != 0 {
		t.Error("a peer turned remote must find its announcements in its inbox")
	}
	f := msgFiles(p.Dormant("dave"))[0]
	m, _ := peekMsg(f)
	m.Expires = msg.FormatTimestamp(time.Now().Add(-time.Hour))
	old := time.Now().AddDate(0, 0, -20)
	if err := os.Chtimes(putMsg(t, p.Dormant("dave"), m), old, old); err != nil {
		t.Fatal(err)
	}
	runOut(t, Clean, "7")
	if len(msgFiles(p.Dormant("dave"))) != 0 || !fileExists(filepath.Join(p.Archive(), m.ID+".json")) {
		t.Error("clean must archive an expired announcement set aside")
	}
}

func TestUnreadableFlagsAreLoudAndNeverOverwritten(t *testing.T) {
	p := sandbox(t)
	initPeer(t, "bob")
	if err := store.AtomicWrite(flagsPath(p), []byte("{broken")); err != nil {
		t.Fatal(err)
	}
	if _, code := runOut(t, Peer, "bob", "pin"); code == 0 {
		t.Error("must refuse to write over an unreadable file")
	}
	if errOut, _ := sendCap(t, "-f", "alice", "bob", "hi"); !strings.Contains(errOut, "retired and pinned peers unknown") {
		t.Errorf("the sender must know the check could not run, got %q", errOut)
	}
	runOut(t, List)
	if !fileExists(filepath.Join(p.Warnings(), "peer-flags-unreadable.warn")) {
		t.Error("an unreadable flag file must leave a sentinel")
	}
}

func TestNullFlagFileIsEmpty(t *testing.T) {
	p := sandbox(t)
	initPeer(t, "bob")
	if err := store.AtomicWrite(flagsPath(p), []byte("null")); err != nil {
		t.Fatal(err)
	}
	if out, code := runOut(t, Peer, "bob", "pin"); code != 0 || !strings.Contains(out, "pinned") {
		t.Errorf("%d %q", code, out)
	}
}

func TestDoctorSurvivesBrokenRegistryWithDormantMail(t *testing.T) {
	p := sandbox(t)
	putMsg(t, p.Dormant("bob"), &msg.Message{ID: "msg-1700000000-aaaa", From: "alice", To: "bob"})
	if err := store.AtomicWrite(p.PeersFile(), []byte("{broken")); err != nil {
		t.Fatal(err)
	}
	if out, _ := runOut(t, Doctor); !strings.Contains(out, "summary") {
		t.Error("doctor must finish")
	}
}

func TestReplaceDoesNotCountAStarSomeoneRead(t *testing.T) {
	p := sandbox(t)
	initPeer(t, "bob")
	runOut(t, Broadcast, "-f", "alice", "-t", "o", "-s", "*", "star")
	ms := multi.Load(p.MultiState("bob"))
	ms.MarkSeen(onlyMsg(t, p, "bob").ID, "sessBOB01")
	_ = multi.Save(p.MultiState("bob"), ms)
	if n := retireOld(p, "bob", "alice", "o", supersedable(p, "bob", "alice", "o")); n != 0 || countInbox(p, "bob") != 0 {
		t.Errorf("counted %d as unread, %d left", n, countInbox(p, "bob"))
	}
}

func TestSpoolFetchDropsExpiredAndRecordsTheVisit(t *testing.T) {
	p := sandbox(t)
	runOut(t, Init, "remote", "--transport", "ssh")
	m := &msg.Message{ID: "msg-1700000000-aaaa", From: "alice", To: "remote", Content: "stale", Broadcast: true,
		Expires: msg.FormatTimestamp(time.Now().Add(-time.Hour))}
	putMsg(t, p.Inbox("remote"), m)
	putMsg(t, p.Inbox("remote"), &msg.Message{ID: "msg-1700000001-aaaa", From: "alice", To: "remote", Content: "current"})
	fetch := func(peer string) string {
		out, _ := capture(t, "", func() int { return spoolFetch(p, peer) })
		return out
	}
	if out := fetch("remote"); strings.Contains(out, "stale") || !strings.Contains(out, "current") {
		t.Errorf("got %q", out)
	}
	if !fileExists(filepath.Join(p.Archive(), m.ID+".json")) {
		t.Error("expired means archived")
	}
	fetch("ghost")
	pf, _ := p.ReadPeers()
	if ls, _ := pf.Peers["remote"]["last_seen"].(string); ls == "" || pf.IsRegistered("ghost") {
		t.Error("a visit is recorded for a registered peer only")
	}
	// A retry of a delivered announcement stays idempotent past its end date.
	initPeer(t, "bob")
	m.From, m.To = "remote", "bob"
	b, _ := msg.Marshal(m)
	if _, code := capture(t, string(b), func() int { return spoolDeposit(p, "remote") }); code != 0 {
		t.Error("retry refused")
	}
}

// Go matches JSON keys whatever their case: a second "From" must not slip past
// checks made on the first one.
func TestSpoolDepositChecksWhatTheReaderWillSee(t *testing.T) {
	p := sandbox(t)
	initPeer(t, "bob")
	initPeer(t, "carol")
	runOut(t, Peer, "carol", "retire")
	dep := func(extra string) int {
		in := `{"id":"msg-1700000000-aaaa","from":"remote","to":"bob","content":"x"` + extra + `}`
		_, code := capture(t, in, func() int { return spoolDeposit(p, "remote") })
		return code
	}
	for _, extra := range []string{`,"From":"alice"`, `,"To":"carol"`, `,"ID":"../../x"`, `,"Content":"` + strings.Repeat("y", 17000) + `"`} {
		if dep(extra) == 0 {
			t.Errorf("accepted %.30s", extra)
		}
	}
	if dep(`,"Thread":"t","unknown":1`) != 0 {
		t.Fatal("a harmless extra must pass")
	}
	b, _ := os.ReadFile(msgFiles(p.Inbox("bob"))[0])
	if s := string(b); strings.Contains(s, "Thread") || !strings.Contains(s, `"thread":"t"`) {
		t.Errorf("the stored form must be canonical, got %s", s)
	}
}

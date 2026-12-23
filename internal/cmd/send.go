package cmd

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/druide67/claude-whisper/internal/msg"
	"github.com/druide67/claude-whisper/internal/multi"
	"github.com/druide67/claude-whisper/internal/peerid"
	"github.com/druide67/claude-whisper/internal/store"
	"github.com/druide67/claude-whisper/internal/warn"
)

type sendOpts struct {
	thread, from, replyTo, session, priority string
	force                                    bool
	// broadcast only: end date, retire earlier announcements of the thread
	until   string
	replace bool
	// set by Broadcast on each copy, never by a flag
	broadcast, aside bool
	expires          string
	// signed with the directory's peer by a session that peer never recorded
	outsider bool
}

// Send implements:
//
//	whisper send [-t thread] [-f from] [-r reply-to] [-s session-title|'*'] [-p normal|urgent] [-F] <peer> <message>
func Send(args []string) int {
	var o sendOpts
	rest, err := parseSendFlags(args, &o)
	if err != nil {
		return errf(1, "%v", err)
	}
	if len(rest) < 2 {
		return errf(1, "Usage: whisper send [-t thread] [-f from] [-r reply-to] [-s session|'*'] [-p normal|urgent] [-F] <peer> <message>")
	}
	if o.until != "" || o.replace || strayFlag(rest) != "" {
		return errf(1, "Error: --until and --replace belong to whisper broadcast: a message to one peer neither expires nor replaces another.")
	}
	to := rest[0]
	content := strings.Join(rest[1:], " ")

	if !peerid.Valid(to) {
		return errf(1, "Error: peer-id must be alphanumeric + dash (got: %s)", to)
	}
	if content == "" {
		return errf(1, "Error: message cannot be empty.")
	}

	p := store.New()
	from := o.from
	if from == "" {
		var cwdPeer string
		if from, cwdPeer = selfPeer(p); cwdPeer != "" {
			fmt.Printf("ℹ️  whisper send: signed %s (this session's peer), not %s (the current directory's). Pass -f to override.\n", from, cwdPeer)
		}
		if o.outsider = from != "" && outsider(p); o.outsider {
			fmt.Printf("⚠️  whisper send: signed %s (the current directory's peer), but this session was not started in its project: replies go to %s's sessions, not here.\n", from, from)
		}
	}
	if from == "" {
		return errf(1, "Error: not initialized. Run whisper init or use --from.")
	}
	if !peerid.Valid(from) {
		return errf(1, "Error: corrupted .whisper-peer (got: %s)", from)
	}

	return sendMessage(p, to, from, content, o)
}

func sendMessage(p store.Paths, to, from, content string, o sendOpts) int {
	// A malformed --reply-to aborts (bash parity): sending anyway would break
	// the hop chain that loop detection relies on. Checked before the dedup
	// ledger so an aborted send doesn't block its own retry.
	if o.replyTo != "" && !peerid.ValidMsgID(o.replyTo) {
		return errf(1, "Error: --reply-to expects a msg-<ts>-<hex> id (got: %s)", o.replyTo)
	}
	// Session target: normalize + validate the grammar (a title or a '#' id
	// prefix), then gate: refused on proof that live sessions exist and none
	// carries the target, advisory otherwise. -F sends anyway.
	if o.session != "" && o.session != peerid.Broadcast {
		o.session = peerid.NormalizeTitle(o.session)
		if err := peerid.ValidateTarget(o.session); err != nil {
			return errf(1, "Error: --session: %v", err)
		}
		selfSID, selfTitle := senderIdentity(p, from)
		if !gateSessionTarget(p, to, o.session, selfSID, selfTitle, o.force) {
			return 1
		}
	}

	// Fail-loud on an unregistered recipient (unless --force): an orphan inbox
	// nobody reads = a silently lost message.
	if _, statErr := os.Stat(p.PeersFile()); statErr == nil {
		pf, err := p.ReadPeers()
		if err == nil && o.session != "" {
			if e, ok := pf.Peers[to]; ok {
				if _, isTransport := e["transport"]; isTransport {
					fmt.Fprintf(os.Stderr, "⚠️  whisper send: %q is a transport peer — its remote binary may predate session routing and ignore -s (mis-delivery risk). Deploy servers first.\n", to)
				}
			}
		}
		if err == nil && !pf.IsRegistered(to) {
			if o.force {
				fmt.Fprintf(os.Stderr, "⚠️  whisper send: peer %q not in peers.json — sending anyway (--force).\n", to)
			} else {
				known := strings.Join(pf.SortedIDs(), ", ")
				fmt.Fprintf(os.Stderr, "Error: peer %q is not a registered peer (peers.json).\n", to)
				fmt.Fprintf(os.Stderr, "       Known peers: %s\n", known)
				fmt.Fprintf(os.Stderr, "       Check spelling, run whisper list, or use --force for a new peer.\n")
				return 1
			}
		}
		if err == nil && isRetired(p, pf, to) {
			return errf(1, "Error: peer %q is retired, nobody reads its mail. Refused (nothing was queued).\n       Back in service: whisper peer %s restore", to, to)
		}
		if err == nil && !o.broadcast {
			if days, ok := dormantFor(p, to, pf.Peers[to], time.Now()); ok {
				fmt.Printf("💤 whisper send: %s is dormant (last prompt %d days ago): the message waits for its next session.\n", to, days)
			}
		}
	}

	prio := o.priority
	if prio == "" {
		prio = "normal"
	}

	// The reply chain is read ONCE: the parent answers two questions — how deep
	// the chain is (loop detection) and WHICH session asked (auto-routing).
	// Reading it twice was an invitation to let the two answers diverge.
	parent := resolveParent(p, o.replyTo, to, from)
	hop := 0
	if parent != nil {
		hop = parent.HopCount + 1
		if o.thread == "" {
			o.thread = parent.Thread // a reply stays in its thread
		}
	}

	// Routing target. An explicit -s from the operator always wins; otherwise a
	// reply is aimed at the session that wrote the parent.
	sessionID := ""
	if o.session == "" {
		sessionID = autoReplyTarget(p, parent, to)
	}
	fromSID, fromTitle := senderIdentity(p, from)
	if o.outsider {
		fromSID, fromTitle = "", "" // a reply addressed to it would wait for nobody
	}
	if o.session == "" && sessionID == "" {
		adviseAmbiguousTarget(p, to, fromSID)
	}

	now := time.Now()
	key := sendKey{
		from: from, to: to, content: content,
		sessionID: sessionID, session: o.session,
		replyTo: o.replyTo, priority: prio, fromSessionID: fromSID,
	}
	// Both gates are CHECKED before either records anything, and the dedup
	// ledger is written only once the message is on disk.
	//
	// Until the review of 27/07/2026 the ledger entry was written first: a send
	// the circuit breaker then refused (nothing queued) still occupied a slot,
	// so the operator who raised the limit and re-sent the identical text inside
	// the 30 s window was told "identical message already sent […] nothing was
	// queued" about a message that had never been sent — reproduced with
	// WHISPER_PAIR_HARD=1. The ledger must only ever remember messages that
	// really reached an inbox.
	//
	// The ledger lock is held across the breaker and the inbox write, so
	// check-then-record stays atomic against a concurrent twin. Lock order is
	// always recent-sends → pair-ledger; nothing takes them the other way round.
	dedup, ok := dedupGate(p, key, now)
	defer dedup.close()
	if !ok {
		return 1 // duplicate inside the window: nothing queued — say so loudly
	}

	// Anti-loop circuit breaker: rate-limit the unordered {from,to} pair. A
	// ping-pong loop between two agents shows up here even when no explicit
	// reply chain (hop_count) links the messages.
	if !pairBreakerOK(p, from, to, now) {
		return 1
	}

	rnd := make([]byte, 4)
	_, _ = rand.Read(rnd)
	id := msg.NewID(now.Unix(), rnd)
	m := &msg.Message{
		ID: id, From: from, To: to,
		Timestamp: msg.FormatTimestamp(now), Content: content,
		Priority: prio, TTL: 3600, HopCount: hop,
		Thread: o.thread, InReplyTo: o.replyTo,
		Session: o.session, SessionID: sessionID,
		FromSessionID: fromSID, FromSession: fromTitle,
		Broadcast: o.broadcast, Expires: o.expires,
	}
	dir := p.Inbox(to)
	if o.aside {
		dir = p.Dormant(to)
	}
	b, err := msg.Marshal(m)
	if err != nil {
		return errf(1, "Error: marshal: %v", err)
	}
	if err := store.AtomicWrite(filepath.Join(dir, id+".json"), b); err != nil {
		return errf(1, "Error: write message: %v", err)
	}
	dedup.commit() // queued for real: only now may it block an identical retry
	ownSentThread(p, from, fromSID, o.thread)

	info := ""
	if o.thread != "" {
		info = fmt.Sprintf(" [%s hop=%d]", o.thread, hop)
	}
	if o.aside {
		fmt.Printf("💤 whisper → %s%s: dormant, set aside for its digest (%s)\n", to, info, id)
		return 0
	}
	fmt.Printf("📤 whisper → %s%s: sent (%s)\n", to, info, id)
	return 0
}

// ownSentThread records, in the sender's own registry, that its session now
// carries the thread it wrote in — so the answer finds it, not a sibling.
func ownSentThread(p store.Paths, from, sid, thread string) {
	if thread == "" || sid == "" {
		return
	}
	release, err := store.Lock(p.MultiState(from))
	if err != nil {
		return
	}
	defer release()
	ms := multi.Load(p.MultiState(from))
	if ms.Sessions[sid] == nil {
		return // a session the hook never saw cannot be routed to anyway
	}
	ms.OwnThread(thread, sid, time.Now().Unix())
	_ = multi.Save(p.MultiState(from), ms)
}

func parseSendFlags(args []string, o *sendOpts) ([]string, error) {
	i := 0
	for i < len(args) {
		switch args[i] {
		case "-t", "--thread":
			if i+1 >= len(args) {
				return nil, fmt.Errorf("--thread needs a value")
			}
			o.thread = args[i+1]
			i += 2
		case "-f", "--from":
			if i+1 >= len(args) {
				return nil, fmt.Errorf("--from needs a value")
			}
			o.from = args[i+1]
			i += 2
		case "-r", "--reply-to":
			if i+1 >= len(args) {
				return nil, fmt.Errorf("--reply-to needs a value")
			}
			o.replyTo = args[i+1]
			i += 2
		case "-s", "--session":
			if i+1 >= len(args) {
				return nil, fmt.Errorf("--session needs a value (a session title, or '*')")
			}
			o.session = args[i+1]
			i += 2
		case "-p", "--priority":
			if i+1 >= len(args) {
				return nil, fmt.Errorf(`--priority needs a value ("normal" or "urgent")`)
			}
			if v := args[i+1]; v != "normal" && v != "urgent" {
				return nil, fmt.Errorf(`--priority must be "normal" or "urgent" (got: %s)`, v)
			}
			o.priority = args[i+1]
			i += 2
		case "--until":
			if i+1 >= len(args) {
				return nil, fmt.Errorf("--until needs a value (3d, 12h, 2006-01-02)")
			}
			o.until = args[i+1]
			i += 2
		case "--replace":
			o.replace = true
			i++
		case "-F", "--force":
			o.force = true
			i++
		default:
			return args[i:], nil
		}
	}
	return args[i:], nil
}

// --- who is speaking --------------------------------------------------------

// senderIdentity resolves the sender's session: the id from the environment
// (CLAUDE_CODE_SESSION_ID is exactly the session_id the hook receives —
// verified 26/07/2026) and the title that session last carried, read from the
// peer's session registry (state/multi/<peer>.json, written by the hook).
//
// Filled on EVERY send, never behind a flag: measured 26/07/2026, 0 of the 289
// messages received by the busiest peer carried any session field, and 5 of 335
// used the targeting that already existed — betting on sender discipline is
// empirically hopeless, so the default has to carry the identity.
//
// Everything here is best-effort by design: outside a session (plain CLI, cron,
// a transport deposit) there is no id, and an untitled session has no title. A
// field that cannot be filled stays ABSENT rather than guessed — a wrong
// identity would auto-route someone's reply into a conversation that never
// asked, which is worse than no identity at all.
func senderIdentity(p store.Paths, from string) (sid, title string) {
	sid = strings.TrimSpace(os.Getenv("CLAUDE_CODE_SESSION_ID"))
	if !peerid.ValidSession(sid) {
		return "", ""
	}
	// The title was recorded by the hook of the peer whose project this session
	// runs in — normally `from`, but --from may claim another peer's identity,
	// so the peer that recorded this session is tried before giving up.
	candidates := []string{from}
	if self := sessionPeer(p); self != "" && self != from {
		candidates = append(candidates, self)
	}
	for _, peer := range candidates {
		if !peerid.Valid(peer) {
			continue
		}
		e := multi.Load(p.MultiState(peer)).Sessions[sid]
		if e == nil {
			continue // this peer has never seen this session — ask the next one
		}
		// The first registry that KNOWS this session is authoritative about its
		// title, including when there is none (untitled is a fact, not a gap):
		// looking further could label the message with a title left behind in
		// another project's registry.
		t := peerid.NormalizeTitle(e.NameOf()) // untitled: its generated name
		if t == "" || peerid.ValidateTitle(t) != nil {
			// A registry title that fails the address grammar (control chars,
			// oversized) must not be copied into a message another agent will
			// render: drop the label, keep the id — the session stays reachable.
			return sid, ""
		}
		return sid, t
	}
	return sid, ""
}

// autoReplyTarget returns the session id a reply must be addressed to: the one
// that WROTE the parent message (msg.FromSessionID).
//
// This is the single fix that repairs the mis-routing measured on 26/07/2026
// (33 % of the verifiable deliveries reached the wrong session of the right
// peer) without asking any sender to change a habit.
//
// Guards:
//   - the parent must come from the peer we are answering (parent.From == to),
//     otherwise the id belongs to another peer's session namespace;
//   - the id must be well-formed;
//   - the asking session must still be RUNNING — heartbeat inside grace AND a
//     live process (see provenRunning). Auto-targeting is a DEFAULT nobody
//     asked for, and a default must never turn an immediate delivery into an
//     8 h wait-then-escalate: a message addressed to a conversation whose
//     window is closed is invisible until WHISPER_ROUTE_TIMEOUT, then handed to
//     the next session (in full by default). Judging that on the heartbeat alone
//     (36 h) proved nothing — review of 27/07/2026, reproduced: a reply sent 3 h
//     after the human closed the asking window was addressed to it anyway.
//   - "no evidence" is still not proof of death, and it comes in two shapes:
//     a peer whose sessions are not observable here at all (empty local
//     registry — a transport peer's conversations live on the remote host, and
//     only the remote can adjudicate) is targeted as before; a machine where
//     the native session registry cannot be read falls back to the heartbeat,
//     because silently disabling auto-routing on such a surface would recreate
//     the mis-addressing this whole path exists to fix.
func autoReplyTarget(p store.Paths, parent *msg.Message, to string) string {
	if parent == nil || parent.From != to || !peerid.ValidSession(parent.FromSessionID) {
		return ""
	}
	sid := parent.FromSessionID
	ms := multi.Load(p.MultiState(to))
	if len(ms.Sessions) > 0 {
		now := time.Now().Unix()
		grace := int64(envInt("WHISPER_SESSION_GRACE", 129600))
		alive, known := provenRunning(ms, now, grace)
		running := ms.Live(sid, now, grace) // no registry: the heartbeat is all we have
		if known {
			running = alive[sid]
		}
		if !running {
			fmt.Fprintf(os.Stderr, "⚠️  whisper send: the session that sent %s is no longer running at %q — this reply goes peer-level: the first session to prompt reads it, never the one that sends it.\n", parent.ID, to)
			return ""
		}
	}
	fmt.Fprintf(os.Stderr, "ℹ️  whisper send: -r %s → reply auto-addressed to the session that wrote it (session_id %s). Pass -s to override.\n", parent.ID, sid)
	return sid
}

// provenRunning answers, for ONE peer, which of its recently-heartbeated
// sessions still own a live Claude Code process.
//
// The heartbeat alone (WHISPER_SESSION_GRACE, 36 h by default) says "this
// conversation prompted recently", never "its window is still open". Measured
// on the live bus 26/07/2026: 5 of the 14 peers carried a session inside grace
// whose process was gone, the oldest by 28 h. The wake watcher already refuses
// to count those (runningSessionCount, wakewait.go); send used to count them,
// which is how a reply got addressed to a closed window and how the ambiguity
// advisory fired on peers running a single conversation.
//
// known=false means "cannot tell", never "nothing is running": the native
// registry (runningSessions, wakewait.go) returns an empty map both when it is
// unreadable and when no Claude Code process exists. Callers fall back to
// heartbeats there — the alternative, treating silence as death, would kill
// auto-routing outright on any surface that does not write that registry.
//
// The watcher tests that trust differently (it checks that the registry lists
// its OWN session): it always runs inside a session, whereas `send` is just as
// often a plain shell, a script or a cron with no session of its own to look
// for. Same evidence, two honest ways of asking whether it applies.
func provenRunning(ms *multi.State, now, grace int64) (alive map[string]bool, known bool) {
	running := runningSessions()
	if len(running) == 0 {
		return nil, false
	}
	alive = make(map[string]bool, len(running))
	for sid, e := range ms.Sessions {
		if now-e.LastSeen <= grace && running[sid] > 0 {
			alive[sid] = true
		}
	}
	return alive, true
}

// --- send-time advisories ---------------------------------------------------

// gateSessionTarget decides whether a -s target may leave: another running session
// carrying it passes, a closed window carrying it waits for it, and the sender's
// own session or an unknown target among proven running sessions is refused.
func gateSessionTarget(p store.Paths, to, target, selfSID, selfTitle string, force bool) bool {
	ms := multi.Load(p.MultiState(to))
	now := time.Now().Unix()
	grace := int64(envInt("WHISPER_SESSION_GRACE", 129600))
	alive, known := provenRunning(ms, now, grace)
	prefix := peerid.PrefixOf(target)
	byOther, byClosed, others := false, false, 0
	for sid, e := range ms.Sessions {
		if now-e.LastSeen > grace || sid == selfSID {
			continue
		}
		running := !known || alive[sid]
		if running {
			others++
		}
		if (prefix != "" && strings.HasPrefix(sid, prefix)) || (prefix == "" && e.Carries(target)) {
			byOther = byOther || running
			byClosed = byClosed || !running
		}
	}
	if byOther {
		return true
	}
	own := (selfTitle != "" && target == selfTitle) || (prefix != "" && selfSID != "" && strings.HasPrefix(selfSID, prefix))
	// A name the registry remembers (closed longer than 36 h, or renamed since)
	// is a real address: its last carrier, or the sender itself.
	if n := ms.Names[target]; prefix == "" && n != nil && n.SID != "" {
		own = own || n.SID == selfSID
		byClosed = byClosed || n.SID != selfSID
	}
	fate := expiryFate(to)
	switch {
	case byClosed:
		fmt.Fprintf(os.Stderr, "⚠️  whisper send: no live session of %q is titled %q: its window is closed, the message waits for it to reopen (%s).\n", to, target, fate)
		return true
	case own && !force:
		fmt.Fprintf(os.Stderr, "Error: %q is YOUR OWN session — a message is never delivered back to the session that wrote it. Refused (nothing was queued).\n", target)
		fmt.Fprintf(os.Stderr, "    -s names the RECIPIENT's session, -f the sender.\n")
		listSiblings(ms, now, grace, selfSID, to)
		return false
	case known && others > 0 && !force:
		fmt.Fprintf(os.Stderr, "Error: no session of %q is titled %q — refused (nothing was queued).\n", to, target)
		listSiblings(ms, now, grace, selfSID, to)
		fmt.Fprintf(os.Stderr, "    If %q is a window that is closed right now, -F queues the message until it reopens.\n", target)
		return false
	}
	fmt.Fprintf(os.Stderr, "⚠️  whisper send: no live session of %q is titled %q — the message waits (%s).\n", to, target, fate)
	if force && others > 0 {
		fmt.Fprintf(os.Stderr, "    Sent anyway (-F).\n")
	}
	return true
}

// expiryFate says what the route timeout does to a message nobody takes, in the
// words a sender needs: where it goes, and that it never comes back to them.
func expiryFate(to string) string {
	hours := int64(envInt("WHISPER_ROUTE_TIMEOUT", 28800)) / 3600
	if escalateMode() == "metadata" {
		return fmt.Sprintf("after %dh it is escalated to another session of %q as metadata only", hours, to)
	}
	return fmt.Sprintf("after %dh it goes in full to another session of %q, never back to you", hours, to)
}

// listSiblings prints the running sessions of `to` a sender may address, itself
// excluded — titles first, then the '#' prefixes of the untitled ones.
func listSiblings(ms *multi.State, now, grace int64, self, to string) {
	_, titles, _ := liveSessions(ms, now, grace, self)
	all := append(quoteAll(titles), liveAnonymousIDs(ms, now, grace, self)...)
	if len(all) == 0 {
		fmt.Fprintf(os.Stderr, "    No other session of %q is running.\n", to)
		return
	}
	fmt.Fprintf(os.Stderr, "    Running sessions you can address: %s\n", strings.Join(all, ", "))
}

// liveAnonymousIDs lists, as '#' + 8 characters, the running untitled sessions
// of a peer other than `self` — the label the hook renders for them.
func liveAnonymousIDs(ms *multi.State, now, grace int64, self string) []string {
	alive, known := provenRunning(ms, now, grace)
	var out []string
	for sid, e := range ms.Sessions {
		if sid == self || e.Title != "" || now-e.LastSeen > grace || (known && !alive[sid]) {
			continue
		}
		out = append(out, "'#"+truncRunes(sid, 8)+"'")
	}
	sort.Strings(out)
	return out
}

// adviseAmbiguousTarget warns when the recipient runs SEVERAL live sessions and
// the message targets none of them: the first session to submit a prompt
// consumes it, and nothing in the delivery path even looks at how many
// conversations were candidates.
//
// Measured 26/07/2026 on real data: 33 % mis-routing on the verifiable subset,
// and two sessions of one peer issuing contradictory production orders to the
// same recipient inside 20 minutes. The message still goes out (exit 0) — this
// is the symmetric counterpart of adviseSessionTarget, not a new refusal.
func adviseAmbiguousTarget(p store.Paths, to, self string) {
	ms := multi.Load(p.MultiState(to))
	now := time.Now().Unix()
	grace := int64(envInt("WHISPER_SESSION_GRACE", 129600))
	live, titles, anonymous := liveSessions(ms, now, grace, self)
	if _, mine := ms.Sessions[self]; mine && self != "" && live == 0 {
		if _, known := provenRunning(ms, now, grace); known {
			fmt.Fprintf(os.Stderr, "ℹ️  whisper send: no other session of %q is running — the message waits for the next one to prompt; it is never delivered back to you.\n", to)
		}
	}
	if live < 2 {
		return
	}
	if alive, known := provenRunning(ms, now, grace); known {
		if h := peerHolder(ms, alive, self); h != "" {
			fmt.Fprintf(os.Stderr, "ℹ️  whisper send: %q has %d live sessions; this message goes to %s, the one that holds its mailbox (whisper holder changes it).\n", to, live, holderLabel(ms, h))
		}
	} else {
		fmt.Fprintf(os.Stderr, "⚠️  whisper send: %q has %d live sessions and this message targets none — whichever one submits a prompt first consumes it.\n", to, live)
	}
	if len(titles) > 0 {
		fmt.Fprintf(os.Stderr, "    Addressable by title: %s — target one with: whisper send -s %q %s \"…\"\n",
			strings.Join(quoteAll(titles), ", "), titles[0], to)
	}
	if anonymous > 0 {
		fmt.Fprintf(os.Stderr, "    %d untitled session(s), reachable only by answering one of their messages: whisper send -r <their-msg-id> %s \"…\"\n", anonymous, to)
	}
	fmt.Fprintln(os.Stderr, "    Or -s '*' to reach every live session.")
}

// liveSessions summarizes a peer's addressable sessions: how many can still
// consume a message, the distinct titles among them (sorted — the map order
// must not leak into advisory output), and how many are untitled.
//
// "Can still consume" = heartbeat inside grace AND, when the native registry
// can tell, a live process (provenRunning). Counting heartbeats alone made the
// ambiguity advisory fire on 5 of the 14 peers of the measured bus (26/07/2026)
// for windows closed hours earlier — and an advisory that cries wolf is an
// advisory nobody follows, which leaves the mis-addressing it was written to
// prevent completely unguarded.
//
// The count is computed here rather than derived from LiveTitles: that helper
// de-duplicates titles, while two sessions sharing one title are still TWO
// candidate consumers.
func liveSessions(ms *multi.State, now, grace int64, self string) (live int, titles []string, anonymous int) {
	alive, known := provenRunning(ms, now, grace)
	seen := map[string]bool{}
	for sid, e := range ms.Sessions {
		if now-e.LastSeen > grace || sid == self {
			continue // too old, or the sender itself, which never receives its own mail
		}
		if known && !alive[sid] {
			continue // heartbeat inside grace, but its window is closed
		}
		live++
		switch {
		case e.Title == "":
			anonymous++
		case !seen[e.Title]:
			seen[e.Title] = true
			titles = append(titles, e.Title)
		}
	}
	sort.Strings(titles)
	return live, titles, anonymous
}

func quoteAll(xs []string) []string {
	out := make([]string, 0, len(xs))
	for _, x := range xs {
		out = append(out, fmt.Sprintf("%q", x))
	}
	return out
}

// --- dedup ledger (state/recent-sends.json) --------------------------------

type ledger struct {
	Entries []ledgerEntry `json:"entries"`
}
type ledgerEntry struct {
	TS  int64  `json:"ts"`
	Key string `json:"key"`
}

func dupWindow() int64 {
	if v := os.Getenv("WHISPER_DUP_WINDOW"); v != "" {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil {
			return n
		}
	}
	return 30
}

// sendKey is everything that makes a send distinct for the anti-duplicate
// ledger.
//
// Until 26/07/2026 the key was from|to|hash(content) — the ROUTING was missing,
// so two identical texts aimed at two different sessions of one peer looked
// like a duplicate and the second was dropped (observed live), as was an
// urgent re-send of a text already sent as normal. Everything that changes
// where a message goes, or how loudly, now belongs to the key.
type sendKey struct {
	from, to, content  string
	sessionID, session string
	replyTo, priority  string
	fromSessionID      string
}

// ledgerKey renders the stable ledger key. The from|to prefix is kept readable
// (the ledger stays greppable by peer pair, and any reader splitting on "|"
// still sees three fields); everything else is folded into one hash with NUL
// separators, so no crafted content can imitate a field boundary. v1 keys hash
// different bytes, so entries written by an older binary simply never match.
func (k sendKey) ledgerKey() string {
	h := sha256.New()
	for _, part := range []string{k.content, k.sessionID, k.session, k.replyTo, k.priority, k.fromSessionID} {
		h.Write([]byte(part))
		h.Write([]byte{0})
	}
	return k.from + "|" + k.to + "|" + hex.EncodeToString(h.Sum(nil))[:16]
}

// dedupTicket is a reservation on the dedup ledger: the check has passed, the
// ledger lock is held, and the entry is written only if commit() is called —
// which the caller does once the message is actually in an inbox. close()
// always runs (defer), commit() only on the happy path.
type dedupTicket struct {
	release func()
	record  func()
}

func (d dedupTicket) commit() {
	if d.record != nil {
		d.record()
	}
}

func (d dedupTicket) close() {
	if d.release != nil {
		d.release()
	}
}

// dedupGate reports whether this send may proceed, and hands back the ticket
// that will record it. A duplicate is REFUSED — and a refusal is a message that
// will not be delivered, so it is fail-loud on both channels: the caller exits
// non-zero and a sentinel lands in state/warnings/ (until 26/07/2026 it printed
// a warning and returned 0, so the sender believed it had sent). A corrupt
// ledger is surfaced and reset (this send isn't deduped but the operator is
// told).
func dedupGate(p store.Paths, k sendKey, now time.Time) (dedupTicket, bool) {
	t := dedupTicket{}
	// Hold the ledger lock across read-modify-write: without it, concurrent
	// sends lost-update the ledger and dedup silently breaks (audit: 60
	// concurrent sends → 1 entry survived). Here the write happens in commit(),
	// so the lock is held by the ticket until the caller closes it.
	if release, err := store.Lock(p.RecentSends()); err == nil {
		t.release = release
	}
	window := dupWindow()
	key := k.ledgerKey()
	nowTS := now.Unix()

	var l ledger
	valid := true
	if b, err := os.ReadFile(p.RecentSends()); err == nil {
		if json.Unmarshal(b, &l) != nil || l.Entries == nil {
			valid = false
		}
	}
	if !valid {
		_ = warn.Write(p, "recent-sends-corrupt", "", map[string]any{
			"detail": "reset; G2 dedup skipped for this send",
		})
		fmt.Fprintln(os.Stderr, "⚠️  whisper send: recent-sends.json corrupt — reset (anti-dup ledger rebuilt). See whisper doctor.")
		_ = os.Remove(p.RecentSends())
		l = ledger{}
	} else {
		for _, e := range l.Entries {
			if e.Key == key && e.TS > nowTS-window {
				_ = warn.Write(p, "send-duplicate", k.from+"-"+k.to, map[string]any{
					"from": k.from, "to": k.to, "window": window, "key": key,
					"target_session": routeLabel(k),
					"in_reply_to":    k.replyTo, "priority": k.priority,
					"detail": "identical send inside the dedup window — REFUSED, nothing queued",
				})
				fmt.Fprintf(os.Stderr, "Error: whisper send: identical message already sent to %q within %ds — REFUSED, nothing was queued.\n", k.to, window)
				fmt.Fprintf(os.Stderr, "       Vary the message or retry after the window. A different session target (-s), parent (-r) or priority (-p) is no longer counted as a duplicate.\n")
				return t, false
			}
		}
	}

	t.record = func() {
		// append + prune
		kept := l.Entries[:0]
		for _, e := range l.Entries {
			if e.TS > nowTS-window {
				kept = append(kept, e)
			}
		}
		kept = append(kept, ledgerEntry{TS: nowTS, Key: key})
		_ = store.AtomicWriteJSON(p.RecentSends(), ledger{Entries: kept})
		// A send that really went out on this pair resolves the refusal condition.
		warn.Clear(p, "send-duplicate", k.from+"-"+k.to)
	}
	return t, true
}

// routeLabel describes a send's routing target for sentinels/logs (never the
// content). "-" = peer-level, whoever consumes first.
func routeLabel(k sendKey) string {
	switch {
	case k.sessionID != "":
		return "id:" + k.sessionID
	case k.session != "":
		return "title:" + truncRunes(k.session, 64)
	default:
		return "-"
	}
}

// resolveParent reads the message named by --reply-to, once, from every place a
// message can legitimately be: archived (the normal case — check-inbox archives
// on delivery), still pending in either inbox, staged by the extension leader,
// or claimed by a session whose archive step failed. Missing ref → nil, with a
// warning (the send proceeds as hop=0 and unrouted, bash parity).
// The id's shape is validated (abort) in sendMessage before we get here.
func resolveParent(p store.Paths, replyTo, to, from string) *msg.Message {
	if replyTo == "" {
		return nil
	}
	dirs := []string{p.Archive(), p.Inbox(to), p.Inbox(from), p.Dormant(to), p.Dormant(from), filepath.Join(p.Root, "run", "processing")}
	claims := filepath.Join(p.Root, "run", "claims")
	if entries, err := os.ReadDir(claims); err == nil {
		for _, e := range entries {
			if e.IsDir() {
				dirs = append(dirs, filepath.Join(claims, e.Name()))
			}
		}
	}
	for _, dir := range dirs {
		b, err := os.ReadFile(filepath.Join(dir, replyTo+".json"))
		if err != nil {
			continue
		}
		if m, err := msg.Parse(b); err == nil {
			return m
		}
	}
	fmt.Fprintf(os.Stderr, "⚠️  whisper send: --reply-to %s not found — sending as hop=0, and without the auto-routing that would have aimed this reply at the asking session.\n", replyTo)
	return nil
}

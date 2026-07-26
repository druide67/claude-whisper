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
	to := rest[0]
	content := strings.Join(rest[1:], " ")

	if !peerid.Valid(to) {
		return errf(1, "Error: peer-id must be alphanumeric + dash (got: %s)", to)
	}
	if content == "" {
		return errf(1, "Error: message cannot be empty.")
	}

	from := o.from
	if from == "" {
		from = readSelfPeer()
	}
	if from == "" {
		return errf(1, "Error: not initialized. Run whisper init or use --from.")
	}
	if !peerid.Valid(from) {
		return errf(1, "Error: corrupted .whisper-peer (got: %s)", from)
	}

	p := store.New()
	return sendMessage(p, to, from, content, o)
}

func sendMessage(p store.Paths, to, from, content string, o sendOpts) int {
	// A malformed --reply-to aborts (bash parity): sending anyway would break
	// the hop chain that loop detection relies on. Checked before the dedup
	// ledger so an aborted send doesn't block its own retry.
	if o.replyTo != "" && !peerid.ValidMsgID(o.replyTo) {
		return errf(1, "Error: --reply-to expects a msg-<ts>-<hex> id (got: %s)", o.replyTo)
	}
	// Session target: normalize + validate the address grammar, then advise
	// (never block) when nothing live currently answers to it.
	if o.session != "" && o.session != peerid.Broadcast {
		o.session = peerid.NormalizeTitle(o.session)
		if err := peerid.ValidateTitle(o.session); err != nil {
			return errf(1, "Error: --session: %v", err)
		}
		adviseSessionTarget(p, to, o.session)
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
	}

	// Routing target. An explicit -s from the operator always wins; otherwise a
	// reply is aimed at the session that wrote the parent.
	sessionID := ""
	if o.session == "" {
		sessionID = autoReplyTarget(p, parent, to)
	}
	if o.session == "" && sessionID == "" {
		adviseAmbiguousTarget(p, to)
	}

	fromSID, fromTitle := senderIdentity(p, from)

	now := time.Now()
	key := sendKey{
		from: from, to: to, content: content,
		sessionID: sessionID, session: o.session,
		replyTo: o.replyTo, priority: prio, fromSessionID: fromSID,
	}
	if !dedupOK(p, key, now) {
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
	}
	b, err := msg.Marshal(m)
	if err != nil {
		return errf(1, "Error: marshal: %v", err)
	}
	if err := store.AtomicWrite(filepath.Join(p.Inbox(to), id+".json"), b); err != nil {
		return errf(1, "Error: write message: %v", err)
	}

	info := ""
	if o.thread != "" {
		info = fmt.Sprintf(" [%s hop=%d]", o.thread, hop)
	}
	fmt.Printf("📤 whisper → %s%s: sent (%s)\n", to, info, id)
	return 0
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
	// so the cwd peer is tried as a fallback before giving up.
	candidates := []string{from}
	if self := readSelfPeer(); self != "" && self != from {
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
		t := peerid.NormalizeTitle(e.Title)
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
//   - it must not be a session we can PROVE is gone. Auto-targeting is a
//     DEFAULT, and a default must never turn an immediate delivery into an 8 h
//     wait-then-escalate. "No evidence" is not proof: a transport peer's
//     sessions live on the remote host, so an empty local registry means
//     unknown, and we target anyway (escalation remains the backstop).
func autoReplyTarget(p store.Paths, parent *msg.Message, to string) string {
	if parent == nil || parent.From != to || !peerid.ValidSession(parent.FromSessionID) {
		return ""
	}
	sid := parent.FromSessionID
	ms := multi.Load(p.MultiState(to))
	if len(ms.Sessions) > 0 {
		grace := int64(envInt("WHISPER_SESSION_GRACE", 129600))
		if !ms.Live(sid, time.Now().Unix(), grace) {
			fmt.Fprintf(os.Stderr, "⚠️  whisper send: the session that sent %s is no longer live at %q — this reply goes peer-level (whoever prompts first reads it).\n", parent.ID, to)
			return ""
		}
	}
	fmt.Fprintf(os.Stderr, "ℹ️  whisper send: -r %s → reply auto-addressed to the session that wrote it (session_id %s). Pass -s to override.\n", parent.ID, sid)
	return sid
}

// --- send-time advisories ---------------------------------------------------

// adviseSessionTarget warns (stderr, never blocks) when no live session of the
// recipient currently carries the targeted title — a typo means 8h of silence
// before escalation, so surface it at send time. The registry is advisory only.
func adviseSessionTarget(p store.Paths, to, title string) {
	ms := multi.Load(p.MultiState(to))
	now := time.Now().Unix()
	grace := int64(envInt("WHISPER_SESSION_GRACE", 129600))
	if ms.AnyLiveTitled(title, now, grace) {
		return
	}
	titles, anonymous := ms.LiveTitles(now, grace)
	fmt.Fprintf(os.Stderr, "⚠️  whisper send: no live session of %q is titled %q — the message will wait (escalated after %dh).\n",
		to, title, int64(envInt("WHISPER_ROUTE_TIMEOUT", 28800))/3600)
	if len(titles) > 0 {
		fmt.Fprintf(os.Stderr, "    Live titled sessions: %s\n", strings.Join(titles, ", "))
	}
	if anonymous > 0 {
		fmt.Fprintf(os.Stderr, "    Plus %d anonymous session(s) — a session must be renamed (UI pencil) to be targetable.\n", anonymous)
	}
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
func adviseAmbiguousTarget(p store.Paths, to string) {
	ms := multi.Load(p.MultiState(to))
	now := time.Now().Unix()
	grace := int64(envInt("WHISPER_SESSION_GRACE", 129600))
	live, titles, anonymous := liveSessions(ms, now, grace)
	if live < 2 {
		return
	}
	fmt.Fprintf(os.Stderr, "⚠️  whisper send: %q has %d live sessions and this message targets none — whichever one submits a prompt first consumes it.\n", to, live)
	if len(titles) > 0 {
		fmt.Fprintf(os.Stderr, "    Addressable by title: %s — target one with: whisper send -s %q %s \"…\"\n",
			strings.Join(quoteAll(titles), ", "), titles[0], to)
	}
	if anonymous > 0 {
		fmt.Fprintf(os.Stderr, "    %d untitled session(s), reachable only by answering one of their messages: whisper send -r <their-msg-id> %s \"…\"\n", anonymous, to)
	}
	fmt.Fprintln(os.Stderr, "    Or -s '*' to reach every live session.")
}

// liveSessions summarizes a peer's addressable sessions: how many heartbeated
// within grace, the distinct titles among them (sorted — the map order must not
// leak into advisory output), and how many are untitled.
//
// The count is computed here rather than derived from LiveTitles: that helper
// de-duplicates titles, while two sessions sharing one title are still TWO
// candidate consumers.
func liveSessions(ms *multi.State, now, grace int64) (live int, titles []string, anonymous int) {
	for _, e := range ms.Sessions {
		if now-e.LastSeen <= grace {
			live++
		}
	}
	titles, anonymous = ms.LiveTitles(now, grace)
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

// dedupOK reports whether this send may proceed, and records it. A duplicate is
// REFUSED — and a refusal is a message that will not be delivered, so it is
// fail-loud on both channels: the caller exits non-zero and a sentinel lands in
// state/warnings/ (until 26/07/2026 it printed a warning and returned 0, so the
// sender believed it had sent). A corrupt ledger is surfaced and reset (this
// send isn't deduped but the operator is told).
func dedupOK(p store.Paths, k sendKey, now time.Time) bool {
	// Hold the ledger lock across read-modify-write: without it, concurrent
	// sends lost-update the ledger and dedup silently breaks (audit: 60
	// concurrent sends → 1 entry survived).
	if release, err := store.Lock(p.RecentSends()); err == nil {
		defer release()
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
				return false
			}
		}
	}

	// append + prune
	kept := l.Entries[:0]
	for _, e := range l.Entries {
		if e.TS > nowTS-window {
			kept = append(kept, e)
		}
	}
	kept = append(kept, ledgerEntry{TS: nowTS, Key: key})
	_ = store.AtomicWriteJSON(p.RecentSends(), ledger{Entries: kept})
	// An accepted send on this pair resolves the refusal condition.
	warn.Clear(p, "send-duplicate", k.from+"-"+k.to)
	return true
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
	dirs := []string{p.Archive(), p.Inbox(to), p.Inbox(from), filepath.Join(p.Root, "run", "processing")}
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

package cmd

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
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

// hookEvent is the JSON Claude Code writes on the hook's stdin.
type hookEvent struct {
	Name           string `json:"hook_event_name"`
	SessionID      string `json:"session_id"`
	TranscriptPath string `json:"transcript_path"`
	// SessionTitle carries the user-set session title (absent when the
	// session was never renamed). Undocumented field, observed 2026-07-12;
	// its absence simply makes the session anonymous.
	SessionTitle string `json:"session_title"`
}

// runCtx bundles one hook run's resolved state.
type runCtx struct {
	p       store.Paths
	peer    string
	consume bool
	sid     string // "" when the session id is unusable (degraded session)
	title   string // verified own title, "" = anonymous
	ms      *multi.State
	now     int64
	grace   int64
	timeout int64 // escalation timeout for targeted messages (seconds)

	// Which sessions of this peer still own a live process — resolved once per
	// run (see runningTargets), never per message: the hook runs at every
	// prompt and must stay under ~200 ms.
	running    map[string]bool
	runningOK  bool // false = the registry cannot tell, fall back to heartbeats
	runningSet bool // resolved flag (a nil map is a legitimate answer)

	// Messages this run RETAINED, with the reason — journaled once per
	// (message, session, reason) so a wait can be diagnosed after the fact.
	held     []map[string]any
	heldMem  map[string]int64 // key "id|reason" → first journaled (run/held/<sid>.json)
	heldDirt bool

	// Unaddressed mail a non-consuming run left to the running holder: holder
	// session id → count, announced in one line instead of previewed.
	waiting map[string]int

	// escalateFull: past the route timeout, an explicit address nobody is proven
	// to carry is delivered IN FULL under a re-routed banner (default), instead
	// of as metadata only (WHISPER_ESCALATE_MODE=metadata, the older contract).
	escalateFull bool
}

// routing decision for one message
type action int

const (
	actSkip     action = iota // not for me — invisible
	actClaim                  // mine (targeted, or untargeted consume-once)
	actStar                   // broadcast: render + mark seen
	actRender                 // render without consuming (non-consuming events, degraded)
	actEscalate               // targeted BY THE OPERATOR, unrouted past timeout — escalate loudly
	actFallback               // auto-targeted, unrouted past timeout — deliver here, in full
)

// CheckInbox is the UserPromptSubmit hook. It reads the Claude Code event JSON
// on stdin, renders pending messages to stdout (which the platform injects into
// the model context), and consumes what it delivered.
//
// Routing: a message carrying a `session` field is delivered ONLY to
// the session whose title matches (claim-before-render, exactly-once); "*"
// goes to every live session; no field = classic consume-once. The fate of a
// targeted message depends on the message's own field alone — a session that
// cannot prove its identity never consumes someone else's mail.
func CheckInbox(args []string) int {
	raw, _ := io.ReadAll(os.Stdin)
	var ev hookEvent
	_ = json.Unmarshal(raw, &ev)

	// Event-gating as an ALLOWLIST (fail-closed): ONLY UserPromptSubmit may
	// consume. What a hook prints on stdout reaches the model for exactly three
	// events — SessionStart, UserPromptSubmit, UserPromptExpansion. Every other
	// event's stdout goes to the debug log and nowhere else (documented, and
	// verified 26/07/2026 in the shipped binary, which discards the hook_success
	// attachment for any other hookEvent). An event whose output nobody reads
	// must not archive a message — that is delivery to nobody. Render-only costs
	// nothing: the message waits for the next real prompt.
	//
	// Stop was evaluated on 26/07/2026 and deliberately left OUT, even though a
	// Stop hook is exactly what makes a message arriving mid-turn visible at the
	// END of that turn instead of at the next human prompt:
	//   - this command renders on plain stdout, which Stop discards — consuming
	//     there would archive toward the debug log;
	//   - the Stop channels that DO reach the model (hookSpecificOutput's
	//     additionalContext, or stderr with exit 2) both keep the turn going,
	//     i.e. they re-wake the model. That is `whisper wake-wait`'s job, and it
	//     never consumes on purpose; the woken turn fires UserPromptSubmit
	//     (measured), so the gain is already there through the one event proven
	//     to inject. Consuming here as well would race two Stop hooks over one
	//     file: the loser archives the message the winner just announced.
	// A Stop run therefore stays harmless: it renders into the void, consumes
	// nothing, and — like every path here — exits 0, which on Stop is the only
	// code that lets the turn end.
	//
	// SessionStart could consume by the injection rule above, and stays
	// render-only anyway: a SUBMITTED PROMPT proves someone is reading, a
	// started session does not (`claude -p`, an editor restoring tabs).
	consume := ev.Name == "UserPromptSubmit"

	p := store.New()

	// Resolve the peer from the project's .whisper-peer (absent vs invalid each get their
	// own fail-loud sentinel).
	cwd := hookProject()
	sha := shaKey(cwd)
	rawPeer, statErr := os.ReadFile(filepath.Join(cwd, ".whisper-peer"))
	if statErr != nil {
		if suggest := suggestPeer(p, cwd); suggest != "" {
			_ = warn.Write(p, "missing-peer", sha, map[string]any{"cwd": cwd, "suggested_peer": suggest})
		}
		return 0
	}
	peer := strings.TrimSpace(string(rawPeer))
	if !peerid.Valid(peer) {
		_ = warn.Write(p, "invalid-peer", sha, map[string]any{"cwd": cwd, "raw_content": truncRunes(peer, 80)})
		return 0
	}
	warn.Clear(p, "missing-peer", sha)
	warn.Clear(p, "invalid-peer", sha)

	rc := &runCtx{
		p: p, peer: peer, consume: consume,
		now:          time.Now().Unix(),
		grace:        int64(envInt("WHISPER_SESSION_GRACE", 129600)),
		timeout:      int64(envInt("WHISPER_ROUTE_TIMEOUT", 28800)),
		escalateFull: escalateMode() == "full",
	}
	if peerid.ValidSession(ev.SessionID) {
		rc.sid = ev.SessionID
	}

	if rc.consume && rc.sid != "" {
		evictElsewhere(p, peer, rc.sid)
	}

	// Serialize against sibling sessions' hooks. A failed lock is never
	// silent (the '*' seen-set could lose updates) but never blocks delivery.
	if release, err := store.Lock(p.MultiState(peer)); err == nil {
		defer release()
		warn.Clear(p, "state-lock-failed", peer)
	} else {
		_ = warn.Write(p, "state-lock-failed", peer, map[string]any{"peer": peer, "error": err.Error()})
	}
	rc.ms = multi.Load(p.MultiState(peer))

	// Own identity: session_title from the event, CONFIRMED against the tail
	// of the transcript (the event value can lag one beat behind a UI rename —
	// observed live; the transcript record is written immediately).
	firstPrompt := false
	if rc.sid != "" {
		rc.title = resolveTitle(ev)
		firstPrompt = rc.ms.Sessions[rc.sid] == nil
		if rc.consume {
			rc.ms.Heartbeat(rc.sid, rc.title, rc.now)
			rc.ms.PruneNames(rc.now - int64(envInt("WHISPER_NAME_RETENTION_DAYS", 30))*86400)
			// Dead sessions of MY peer, and my own sid: their claims are mine to
			// return, wherever each message turns out to be addressed.
			for _, dead := range rc.ms.GC(rc.now, rc.grace) {
				reinboxClaims(p, dead, "")
			}
			reclaimUnknown(rc)
			// My own leftovers mean a crashed render or a failed archive on a
			// previous run — re-inbox them so this run re-delivers/re-archives
			// (re-delivery over loss; my claim dir is normally empty here).
			reinboxClaims(p, rc.sid, "")
			defer func() { _ = multi.Save(p.MultiState(peer), rc.ms) }()
		}
	}

	// Peer-level heartbeat (doctor freshness), before the empty-inbox exit.
	if consume {
		_ = p.UpdatePeers(func(pf *store.PeersFile) { pf.TouchLastSeen(peer, time.Now()) })
	}

	if consume && firstPrompt {
		if pf, err := p.ReadPeers(); err == nil && isRetired(p, pf, peer) {
			fmt.Printf("⚠ whisper: peer %s is RETIRED: mail to it is refused and announcements skip it. Tell the user; back in service: whisper peer %s restore\n", peer, peer)
		}
	}

	// A wake lock-out must be seen where its session reads: at every prompt, and
	// in the sentinels, until it is lifted. Silent, it can last for weeks.
	if rc.consume && rc.sid != "" && wakeTrippedFor(p, rc.sid, true) {
		if !fileExists(filepath.Join(p.Warnings(), "wake-tripped-"+rc.sid+".warn")) {
			_ = warn.Write(p, "wake-tripped", rc.sid, map[string]any{"session": rc.sid, "peer": peer})
		}
		lifts := "It stays locked until"
		if h := wakeTripHold(); h > 0 {
			lifts = fmt.Sprintf("It lifts by itself %d h after the lock-out; sooner with", int(h.Hours()))
		}
		fmt.Printf("⚠ whisper: autonomous wake is LOCKED for this session (wake budget exceeded) — mail only reaches it when someone prompts. %s: whisper wake reset %s\n", lifts, rc.sid)
	}

	files := collectMessages(p, peer)
	digest, digested, expired := rc.takeDigest()
	if len(files) == 0 && len(digested)+len(expired) == 0 {
		if rc.consume && rc.sid != "" {
			rc.saveHeld() // an empty inbox is exactly when the hold memory is stale
		}
		return 0
	}

	// Pass 1 — parse + route every message (no side effects except hop-drop
	// and unrouted-pending bookkeeping), so budget/pending counts only cover
	// messages this session may actually render.
	type item struct {
		f   string
		m   *msg.Message
		act action
	}
	hopHard := envInt("WHISPER_HOP_HARD", 20)
	var consumed []string
	var items []item
	for _, f := range files {
		m, ok := readMsg(p, f)
		if !ok {
			continue
		}
		// A message addressed to ANOTHER peer must never be rendered here. The
		// inbox directory used to be taken as proof of the addressee, and it is
		// not one: run/claims/ and run/processing/ are global, and both could
		// deposit a foreign message into this inbox (see redirectStray). Every
		// message goes through the check, so a repaired one also gets its
		// sentinel cleared. Placed before the hop check on purpose — one peer's
		// hook must not archive another peer's mail, whatever its hop count.
		to, ok := addressee(p, f, m)
		if !ok {
			continue // unusable recipient: sentinel written, left for a human
		}
		if to != peer {
			if consume {
				redirectStray(p, f, to, m)
			}
			continue
		}
		if m.HopCount > hopHard {
			if consume {
				_ = warn.Write(p, "hop-overflow", msgKey(f), map[string]any{
					"msg_id": m.ID, "from": m.From, "thread": m.Thread, "hop": m.HopCount,
				})
				if archiveMsg(p, f) {
					rc.ms.Forget(m.ID)
				}
			}
			continue
		}
		if m.Expired(time.Unix(rc.now, 0)) {
			if consume && archiveMsg(p, f) {
				if len(rc.ms.Seen[m.ID]) > 0 {
					consumed = append(consumed, m.ID+"(expired)") // a session read it
				} else {
					expired = append(expired, m.ID)
				}
				rc.ms.Forget(m.ID)
				warn.Clear(p, "unrouted-pending", msgKey(f))
			}
			continue
		}
		if act := route(rc, f, m); act != actSkip {
			items = append(items, item{f, m, act})
		}
	}

	// Pass 2 — render within the output budget, consuming as we go.
	inlineMax := envInt("WHISPER_INLINE_MAX", 3000)
	outputMax := envInt("WHISPER_OUTPUT_MAX", 8000)
	hopMax := envInt("WHISPER_HOP_MAX", 8)

	var context strings.Builder
	var rendered []string  // every id put on stdout, consumed or not
	var escalated []string // sentinel keys to clear once the banner is out
	senders := map[string]any{}
	count, pending := 0, 0
	context.WriteString(digest) // first, so it counts against the output budget
	if len(expired) > 0 {
		ids := strings.Join(expired[:min(len(expired), 5)], ", ")
		if len(expired) > 5 {
			ids += ", …"
		}
		fmt.Fprintf(&context, "\n> _(%d announcement(s) past their end date, archived unread: %s)_", len(expired), ids)
	}

	for i, it := range items {
		// Body computation is PURE (no consumption): the budget check must
		// run before any claim, or a claimed-then-budget-cut message would be
		// consumed without ever being rendered.
		body := renderBody(p, it.m, filepath.Base(it.f), inlineMax, hopMax, it.act == actStar)
		switch it.act {
		case actEscalate:
			body = escalationBanner(rc, it.f, it.m)
		case actFallback:
			body = fallbackBanner(rc, it.f, it.m) + body
		}
		if (count > 0 || digest != "") && context.Len()+len(body) > outputMax {
			pending = len(items) - i // nothing consumed for deferred items
			break
		}

		// Consume, THEN emit — never emit content this session doesn't own.
		switch it.act {
		case actClaim:
			claimed, ok := claim(rc, it.f)
			if !ok {
				continue // lost the race — a sibling owns it
			}
			archiveClaimed(rc, claimed, it.m)
			consumed = append(consumed, it.m.ID)
			rc.ms.OwnThread(it.m.Thread, rc.sid, rc.now)
		case actFallback:
			claimed, ok := claim(rc, it.f)
			if !ok {
				continue // lost the race — a sibling took the fallback
			}
			archiveClaimed(rc, claimed, it.m)
			consumed = append(consumed, it.m.ID+"(peer-level)")
			rc.ms.OwnThread(it.m.Thread, rc.sid, rc.now)
			// Delivered in full: the wait this sentinel reported is over.
			warn.Clear(p, "unrouted-pending", msgKey(it.f))
		case actEscalate:
			if !escalateClaim(rc, it.f, it.m) {
				continue // someone else escalated first
			}
			consumed = append(consumed, it.m.ID+"(escalated)")
			escalated = append(escalated, msgKey(it.f))
		case actStar:
			if rc.consume && rc.sid != "" {
				rc.ms.MarkSeen(it.m.ID, rc.sid)
				tryArchiveMulti(rc, it.f, it.m.ID)
				consumed = append(consumed, it.m.ID+"(seen)")
			}
		}
		context.WriteString(body)
		rendered = append(rendered, it.m.ID)
		if s := senderSession(it.m); s != nil {
			senders[it.m.ID] = s
		}
		count++
	}

	// Housekeeping: seen-entries whose message vanished (lost archive race)
	// must not survive forever — nor the hold memory of a message that left.
	if rc.consume && rc.sid != "" {
		rc.ms.PruneSeen(func(id string) bool { return fileExists(filepath.Join(p.Inbox(rc.peer), id+".json")) })
		rc.saveHeld()
	}

	if count > 0 || len(consumed) > 0 || len(rc.held) > 0 || len(digested)+len(expired) > 0 {
		entry := map[string]any{
			"ev": ev.Name, "sid": rc.sid, "title": rc.title, "peer": peer,
			"consume": consume, "rendered": count, "consumed": consumed,
		}
		// What this run RETAINED and why. A run that holds nothing writes no
		// such key; a journal reader tolerates its absence like any optional key.
		if len(rc.held) > 0 {
			entry["held"] = rc.held
			if evTitle := peerid.NormalizeTitle(ev.SessionTitle); evTitle != "" && evTitle != rc.title {
				entry["own_title_event"] = truncRunes(evTitle, 64)
			}
		}
		if len(digested) > 0 {
			entry["digest"] = digested
		}
		if len(expired) > 0 {
			entry["expired"] = expired
		}
		// A non-consuming pass (SessionStart & co) used to journal only a
		// count, so the audit trail could not say WHICH messages it had put
		// on screen — the 26/07 delivery survey had to approximate them by
		// age. Name them whenever they aren't already named by `consumed`.
		if len(rendered) != len(consumed) {
			entry["rendered_ids"] = rendered
		}
		// WHO spoke, per message. The log named the sid/title of the RECEIVER
		// only, so a post-mortem could not reconstruct which conversation of a
		// peer had issued an order — the 26/07 incident (two sessions of one
		// peer, contradictory production orders 20 min apart) could only be
		// reconstructed by hand. The sender's own words for it, never resolved
		// against any registry: this is an audit trail, not an authority.
		if len(senders) > 0 {
			entry["senders"] = senders
		}
		journal(p, entry)
	}
	fmt.Print(rc.waitingNotice())
	if context.Len() == 0 {
		return 0
	}
	fmt.Print(renderOutput(context.String(), count, pending))
	// The escalation banners are now rendered AND journaled — the loud delivery
	// happened, so the unrouted condition is resolved. The sentinel written in
	// escalateClaim only outlives a crash between the claim and this point
	// (leaving it forever was the 14-17/07 bug: resolved sentinels nagging).
	for _, key := range escalated {
		warn.Clear(p, "unrouted", key)
	}
	return 0
}

// journal appends one line to state/delivery.log — the audit trail of WHO
// rendered/consumed WHAT (incident instrumentation: a message archived by a
// run whose output reached nobody must be reconstructable after the fact).
// Best-effort, never blocks delivery.
func journal(p store.Paths, fields map[string]any) {
	fields["ts"] = time.Now().UTC().Format("2006-01-02T15:04:05Z")
	b, err := json.Marshal(fields)
	if err != nil {
		return
	}
	f, err := os.OpenFile(filepath.Join(p.State(), "delivery.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return
	}
	defer f.Close()
	_, _ = f.Write(append(b, '\n'))
}

// route decides what this session may do with one message. The decision for a
// targeted message depends ONLY on the message's own address and this session's
// PROVEN identity — never on registry guesses.
//
// Trust order, straight from msg.Target(): a session id wins over a title. An id
// cannot collide, cannot be renamed, and every session has one, whereas a title
// is optional — measured 26/07/2026, the peers accumulating the most waiting
// time ran title-less sessions, structurally unaddressable until then. So a
// message carrying BOTH a title that matches me and an id that does not is
// refused: the weaker field must never rescue a delivery the stronger one
// denies.
func route(rc *runCtx, f string, m *msg.Message) action {
	sid, title := m.Target()
	// Never hand a message back to the session that wrote it: its author knows the
	// content. A broadcast counts as seen by its author, and is archived only once
	// another session has read it too — never while its author is its only reader.
	if ownMessage(rc, m) {
		if title == peerid.Broadcast && rc.consume {
			rc.ms.MarkSeen(m.ID, rc.sid)
			if len(rc.ms.Seen[m.ID]) > 1 {
				tryArchiveMulti(rc, f, m.ID)
			}
		}
		rc.hold(m, targetOf(m), "own-message")
		return actSkip
	}
	// `returned_by` is NOT read here, deliberately: nothing in this binary
	// writes it (the `whisper return` verb was withdrawn, 27/07/2026 review) and
	// spoolDeposit refuses a deposit that carries one, so the only way a message
	// could arrive with the field set is a hand edit. Honouring it would mean a
	// list of session ids — which travel in clear in from_session_id and in the
	// banners — could suppress a delivery. Delivery is decided by the address
	// alone.
	var act action
	switch {
	case sid != "":
		act = routeByID(rc, f, m, sid)
	case title == "":
		if owner := threadOwner(rc.ms, m, rc.peer, rc.now, rc.grace); owner != "" {
			return routeByThread(rc, f, m, owner)
		}
		act = actClaim // consume-once via claim (uniform exactly-once)
		if !rc.consume {
			act = actRender
		}
		return rc.toHolder(m, act)
	case title == peerid.Broadcast:
		return routeStar(rc, f, m)
	case peerid.IsPrefix(peerid.NormalizeTitle(title)):
		act = routeByPrefix(rc, f, m, peerid.PrefixOf(peerid.NormalizeTitle(title)))
	default:
		act = routeByTitle(rc, f, m, peerid.NormalizeTitle(title))
	}
	if act == actFallback || act == actEscalate {
		return rc.toHolder(m, act) // a re-route is peer-level mail too
	}
	return act
}

// threadOwner returns the session of this peer that carries m's thread (the last
// to send or read in it) while the registry still knows it — never m's author.
func threadOwner(ms *multi.State, m *msg.Message, peer string, now, grace int64) string {
	o := ms.Threads[m.Thread]
	if m.Thread == "" || o == nil {
		return ""
	}
	if e := ms.Sessions[o.SID]; e == nil || now-e.LastSeen > grace {
		return ""
	}
	if m.From == peer && m.FromSessionID == o.SID {
		return ""
	}
	return o.SID
}

// routeByThread gives unaddressed mail of a known thread to the session carrying
// it; a closed carrier keeps it until the route timeout, then the holder takes it.
func routeByThread(rc *runCtx, f string, m *msg.Message, owner string) action {
	if !rc.consume {
		return actSkip // owned mail waits for a prompt, like any addressed message
	}
	if rc.sid == owner {
		return actClaim
	}
	label := "thread " + truncRunes(m.Thread, 64)
	if alive, known := rc.runningTargets(); known && alive[owner] {
		rc.hold(m, label, "thread-owner-elsewhere")
		return actSkip
	}
	if expiredTargeted(rc, f) {
		return rc.toHolder(m, actFallback)
	}
	rc.hold(m, label, "thread-owner-closed")
	return actSkip
}

// toHolder lets mail that no address settles through in the peer's holder
// session only (peerHolder); elsewhere it is held, never taken. When the
// registry cannot tell who runs, the first consuming session takes it as before.
func (rc *runCtx) toHolder(m *msg.Message, act action) action {
	alive, known := rc.runningTargets()
	if !rc.consume {
		alive, known = rc.startupTargets()
	}
	if !known || rc.sid == "" {
		return act
	}
	author := ""
	if m.From == rc.peer {
		author = m.FromSessionID
	}
	if h := peerHolder(rc.ms, alive, author); h != "" && h != rc.sid {
		if !rc.consume {
			if rc.waiting == nil {
				rc.waiting = map[string]int{}
			}
			rc.waiting[h]++
		}
		rc.hold(m, targetOf(m), "not-holder")
		return actSkip
	}
	return act
}

// startupTargets is runningTargets for a session that has not prompted yet: it is
// in no peer registry, so it cannot vouch for itself. Its siblings still can, and
// a preview of mail they will take reads as delivered, then lost.
func (rc *runCtx) startupTargets() (map[string]bool, bool) {
	alive, known := provenRunning(rc.ms, rc.now, rc.grace)
	if known && rc.ms.Sessions[rc.sid] != nil {
		alive[rc.sid] = true // resumed: known here, maybe not yet in the native registry
	}
	return alive, known
}

// waitingNotice says where the mail this session does not show is waiting, and
// how to take it. "" when nothing waits.
func (rc *runCtx) waitingNotice() string {
	var b strings.Builder
	for _, h := range slices.Sorted(maps.Keys(rc.waiting)) {
		fmt.Fprintf(&b, "📭 whisper: %d message(s) wait for session %s, which takes the unaddressed mail of %s. Not shown here, not lost. "+
			"Tell the user in one line. Only if they ask for that mail in THIS session: whisper holder me (it arrives at their next prompt).\n",
			rc.waiting[h], holderLabel(rc.ms, h), rc.peer)
	}
	return b.String()
}

// ownMessage reports whether this session wrote m. Same peer only: a session id
// read from another peer's message says nothing about this one.
func ownMessage(rc *runCtx, m *msg.Message) bool {
	return rc.sid != "" && m.From == rc.peer && m.FromSessionID == rc.sid
}

// targetOf names a message's address for the hold journal.
func targetOf(m *msg.Message) string {
	if sid, title := m.Target(); sid != "" {
		return sid
	} else if title != "" {
		return title
	}
	return "(any session)"
}

// escalateMode reads WHISPER_ESCALATE_MODE: "full" (default) or "metadata".
// Anything else clamps to the default — a typo must never quietly restore the
// content-losing fate.
func escalateMode() string {
	if v := strings.ToLower(strings.TrimSpace(os.Getenv("WHISPER_ESCALATE_MODE"))); v == "metadata" {
		return v
	}
	return "full"
}

// expiredFate: past the route timeout with no proof anyone carries the target,
// an automatic address falls back in full, and so does an explicit one unless
// WHISPER_ESCALATE_MODE=metadata asks for the metadata-only escalation.
func expiredFate(rc *runCtx, m *msg.Message) action {
	if autoTargeted(m) || rc.escalateFull {
		return actFallback
	}
	return actEscalate
}

// hold records that this run retained message m (addressed elsewhere) and why,
// once per (message, session, reason) — a line per look would drown the journal.
// Only a consuming run with a proven identity records: a SessionStart holds by design.
func (rc *runCtx) hold(m *msg.Message, target, reason string) {
	if !rc.consume || rc.sid == "" {
		return
	}
	if rc.heldMem == nil {
		rc.heldMem = loadHeld(rc.p, rc.sid)
	}
	key := m.ID + "|" + reason
	if _, seen := rc.heldMem[key]; seen {
		return
	}
	rc.heldMem[key] = rc.now
	rc.heldDirt = true
	rc.held = append(rc.held, map[string]any{
		"id": m.ID, "from": m.From, "target": truncRunes(target, 64), "reason": reason,
	})
}

// heldPath is the per-session memory of journaled holds. Under run/ (ephemeral,
// machine-local): it names a session id and means nothing on another host.
func heldPath(p store.Paths, sid string) string {
	return filepath.Join(p.Root, "run", "held", sid+".json")
}

func loadHeld(p store.Paths, sid string) map[string]int64 {
	out := map[string]int64{}
	b, err := os.ReadFile(heldPath(p, sid))
	if err == nil {
		_ = json.Unmarshal(b, &out)
	}
	if out == nil {
		out = map[string]int64{}
	}
	return out
}

// saveHeld persists the hold memory minus the messages that left the inbox:
// bounded by what is still pending, never by time. Called at the end of every
// consuming run with an identity — one stat when there is nothing to remember.
func (rc *runCtx) saveHeld() {
	if rc.sid == "" {
		return
	}
	if rc.heldMem == nil {
		if !fileExists(heldPath(rc.p, rc.sid)) {
			return
		}
		rc.heldMem = loadHeld(rc.p, rc.sid)
	}
	for key := range rc.heldMem {
		id := key
		if i := strings.IndexByte(key, '|'); i >= 0 {
			id = key[:i]
		}
		if !fileExists(filepath.Join(rc.p.Inbox(rc.peer), id+".json")) {
			delete(rc.heldMem, key)
		}
	}
	if len(rc.heldMem) == 0 {
		_ = os.Remove(heldPath(rc.p, rc.sid))
		return
	}
	_ = store.EnsureDir(filepath.Dir(heldPath(rc.p, rc.sid)))
	_ = store.AtomicWriteJSON(heldPath(rc.p, rc.sid), rc.heldMem)
}

// routeByID routes a message addressed to ONE session id.
//
// No title fallback and no re-identification: an id is never renamed, so a
// mismatch is a real mismatch. A session whose own id failed validation
// (rc.sid == "") cannot equal a non-empty target, which is precisely the
// invariant we want — an identity that cannot be proven never consumes somebody
// else's mail. Same for a malformed or foreign id in the message: it matches
// nobody here, so the worst case stays a loud wait.
func routeByID(rc *runCtx, f string, m *msg.Message, target string) action {
	if rc.consume && rc.sid != "" && rc.sid == target {
		warn.Clear(rc.p, "unrouted-pending", msgKey(f))
		return actClaim
	}
	// Liveness is asked BEFORE age (inverted 27/07/2026 — it used to come
	// second). Age says nothing about where a message belongs: a target that is
	// running is simply not at its keyboard yet, and handing its mail to another
	// conversation after 8 h is the mis-routing this address exists to prevent —
	// on the automatic path the whole content went, so the blast radius was a
	// production order landing in the wrong conversation. `known` is only true
	// when the native registry sees OUR OWN process (consumableSet), i.e. when it
	// proves it covers this surface; otherwise nothing here decides.
	if rc.consume {
		if alive, known := rc.runningTargets(); known && alive[target] {
			rc.hold(m, target, "target-id-live-elsewhere")
			return actSkip // it keeps its mail, however long it takes
		}
		// Proven gone (provenGone: POSITIVE evidence, never mere absence). The
		// timeout exists for the DOUBT, and there is none here: a window that is
		// not running cannot take this message. An address nobody asked for must
		// not cost a delivery, so a reply auto-addressed by the tool (`-r`, see
		// autoTargeted) falls back to the peer level NOW — before that address
		// existed this very reply reached the next prompt (measured p50 33 min
		// against the 8 h it waited since). An explicit -s is the operator's
		// choice and keeps its metadata-only escalation on the timeout:
		// withholding the content until a reader opts in is the whole point of
		// that address.
		if autoTargeted(m) && rc.provenGone(target) {
			return actFallback
		}
	}
	if expiredTargeted(rc, f) {
		// Same rule for a target we could NOT prove anything about: past the
		// timeout the message is delivered here, in full (metadata only when
		// the operator asked for it and the address was explicit).
		return expiredFate(rc, m)
	}
	// Waiting. A target that cannot consume is worth surfacing NOW in
	// doctor/whisperbar rather than at the escalation timeout: a malformed,
	// retired or foreign-namespace id can never match anyone, and 8h of silence
	// is how the 26/07 mis-routing stayed invisible for weeks. The registry is
	// advisory only — this writes a sentinel, it decides nothing.
	if rc.consume && rc.sid != "" && !rc.sessionCanConsume(target) {
		_ = warn.Write(rc.p, "unrouted-pending", msgKey(f), map[string]any{
			"msg_id": m.ID, "from": m.From, "target_session_id": truncRunes(target, 64),
			"on_timeout": timeoutFate(rc, m),
		})
		rc.hold(m, target, "target-id-unknown")
	} else if rc.sid == "" {
		rc.hold(m, target, "identity-unproven")
	} else {
		rc.hold(m, target, "target-id-live-elsewhere")
	}
	return actSkip
}

// autoTargeted reports whether a message's session address was chosen BY THE
// TOOL (the reply path) rather than BY THE OPERATOR.
//
// The distinction is carried by a CONVENTION, not by a new field: `session` (a
// title, or '*') is only ever written by an explicit `-s`, while `session_id`
// is only ever filled by send's auto-reply targeting (autoReplyTarget) — no
// flag sets it. So "an id and no title" = automatic, "a title is there" =
// deliberate. A convention rather than a boolean because the on-disk format is
// a public interface (whisperbar, the VS Code extension, remote binaries that
// deposit over the transport): a new field would have to be understood by every
// reader AND written by every older sender to mean anything, whereas this
// describes what all of them already write, and an old message keeps its old
// (explicit) fate.
//
// If a flag is ever added that lets an operator address a session BY ID, it
// MUST mark the message explicitly — reading "id alone" as automatic would then
// silently downgrade a deliberate address to a peer-level delivery.
func autoTargeted(m *msg.Message) bool {
	return m.SessionID != "" && m.Session == ""
}

// timeoutFate says, in the sentinel an operator reads, what will happen to a
// waiting targeted message once the route timeout expires. A wait whose outcome
// is unknown is a wait nobody can triage.
func timeoutFate(rc *runCtx, m *msg.Message) string {
	if autoTargeted(m) {
		return "delivered peer-level, in full (the address was automatic)"
	}
	if rc.escalateFull {
		return "delivered peer-level, in full, under a re-routed banner (WHISPER_ESCALATE_MODE=full)"
	}
	return "escalated to the next session, metadata only (WHISPER_ESCALATE_MODE=metadata)"
}

// routeByTitle routes a message addressed to one session title.
func routeByTitle(rc *runCtx, f string, m *msg.Message, target string) action {
	if rc.consume && rc.sid != "" && (rc.title == target || rc.selfCarries(target)) {
		warn.Clear(rc.p, "unrouted-pending", msgKey(f))
		return actClaim
	}
	// A name I carried before (any rename ago, within the name memory) that no
	// running session carries now is still mine.
	if n := rc.ms.Names[target]; rc.consume && rc.sid != "" && n != nil && n.SID == rc.sid && !rc.anyTitledCanConsume(target) {
		warn.Clear(rc.p, "unrouted-pending", msgKey(f))
		return actClaim
	}
	// Re-identification: I carried this title until recently, the message
	// arrived BEFORE my rename (local mtime vs local renamed_at — no remote
	// clocks involved), and nobody able to consume carries it now. A matching
	// session exists after all — the unrouted-pending condition is resolved
	// (leaving it was a nag: sentinel outliving a delivered message).
	if rc.consume && rc.sid != "" {
		if e := rc.ms.Sessions[rc.sid]; e != nil && e.PrevTitle == target &&
			mtimeOf(f) < e.RenamedAt && !rc.anyTitledCanConsume(target) {
			warn.Clear(rc.p, "unrouted-pending", msgKey(f))
			return actClaim
		}
	}
	// Liveness BEFORE age, exactly as in routeByID (the two halves of the same
	// rule; this one was still inverted after the 27/07/2026 fix). A window that
	// carries the title and owns a live process is not unreachable, it is simply
	// not at its keyboard yet: escalating its mail at the timeout empties the
	// inbox of the one conversation the operator chose, and it never learns the
	// message existed. Only a PROVEN carrier holds it back — when the registry
	// cannot tell, the timeout stays the judge, as before.
	if rc.consume {
		if _, known := rc.runningTargets(); known && rc.anyTitledCanConsume(target) {
			rc.hold(m, target, "target-title-live-elsewhere")
			return actSkip // it keeps its mail, however long it takes
		}
	}
	// A title is only ever set by an explicit -s. Past the timeout, with no
	// proof that anyone carries it, expiredFate decides (full by default).
	if expiredTargeted(rc, f) {
		return expiredFate(rc, m)
	}
	// Waiting. If nobody able to consume carries the title, make it visible NOW
	// in doctor/whisperbar rather than 8h from now.
	if rc.consume && rc.sid != "" && !rc.anyTitledCanConsume(target) {
		_ = warn.Write(rc.p, "unrouted-pending", msgKey(f), map[string]any{
			"msg_id": m.ID, "from": m.From, "target_session": truncRunes(target, 64),
			"on_timeout": timeoutFate(rc, m),
		})
		rc.hold(m, target, "target-title-unknown")
	} else if rc.sid == "" {
		rc.hold(m, target, "identity-unproven")
	} else {
		rc.hold(m, target, "target-title-live-elsewhere")
	}
	return actSkip
}

// routeByPrefix routes a message addressed as '#<start of a session id>', the
// label the hook renders for an untitled sender. Same shape as routeByTitle
// minus re-identification (an id is never renamed); the atomic claim settles a collision.
func routeByPrefix(rc *runCtx, f string, m *msg.Message, prefix string) action {
	shown := "#" + prefix
	if rc.consume && rc.sid != "" && strings.HasPrefix(rc.sid, prefix) {
		warn.Clear(rc.p, "unrouted-pending", msgKey(f))
		return actClaim
	}
	if rc.consume {
		if _, known := rc.runningTargets(); known && rc.anyPrefixedCanConsume(prefix) {
			rc.hold(m, shown, "target-prefix-live-elsewhere")
			return actSkip
		}
	}
	if expiredTargeted(rc, f) {
		return expiredFate(rc, m)
	}
	if rc.consume && rc.sid != "" && !rc.anyPrefixedCanConsume(prefix) {
		_ = warn.Write(rc.p, "unrouted-pending", msgKey(f), map[string]any{
			"msg_id": m.ID, "from": m.From, "target_session": truncRunes(shown, 64),
			"on_timeout": timeoutFate(rc, m),
		})
		rc.hold(m, shown, "target-prefix-unknown")
	} else if rc.sid == "" {
		rc.hold(m, shown, "identity-unproven")
	} else {
		rc.hold(m, shown, "target-prefix-live-elsewhere")
	}
	return actSkip
}

// --- who can still consume ---------------------------------------------------
//
// A heartbeat inside WHISPER_SESSION_GRACE (36 h) says "this conversation
// prompted recently", never "its window is still open". Measured on the live
// bus 26/07/2026: 5 of 14 peers carried a session inside grace whose process
// had been gone for hours, up to 28 h. Routing decisions and the sentinels that
// make a wait visible must not rest on that: until 27/07/2026 the
// unrouted-pending sentinel was written only when the target had NOT
// heartbeated within 36 h, i.e. never in the most frequent case (window closed
// this morning, heartbeat fresh) — the wait it exists to expose was invisible
// in doctor, in state/warnings/ and in the menu-bar app alike.

// runningTargets resolves, once per run, which sessions of this peer own a live
// Claude Code process (provenRunning, shared with send).
//
// The native registry only DECIDES when it proves it covers this surface, and
// it proves that by knowing about US: check-inbox always runs inside a session,
// so a registry that cannot see our own process (CLAUDE_CONFIG_DIR divergence
// between the hook's shell and the app, another entrypoint, an isolated
// profile) says "cannot tell", never "nothing is running". Same test as the
// wake watcher (runningSessionCount, wakewait.go); `send` trusts it differently
// because it is just as often a plain shell with no session of its own.
func (rc *runCtx) runningTargets() (map[string]bool, bool) {
	if !rc.runningSet {
		rc.runningSet = true
		rc.running, rc.runningOK = consumableSet(rc.ms, rc.now, rc.grace, rc.sid)
	}
	return rc.running, rc.runningOK
}

// consumableSet is runningTargets' evidence rule, callable without a runCtx:
// the sessions of one peer that own a live process, or (nil, false) when the
// native registry cannot prove it covers this surface — it proves that by
// knowing about `self`.
func consumableSet(ms *multi.State, now, grace int64, self string) (map[string]bool, bool) {
	alive, known := provenRunning(ms, now, grace)
	if !known || self == "" || !alive[self] {
		return nil, false
	}
	return alive, true
}

// provenGone reports POSITIVE evidence that the session addressed by sid cannot
// take a message: the peer's own registry HAS an entry for it (so a live process
// would necessarily appear in the proof set — provenRunning only ever walks
// those entries) AND that process is not there.
//
// The distinction the caller needs is "proven dead" versus "unknown", and the
// two were conflated until 27/07/2026: a session absent from
// state/multi/<peer>.json was read as dead and its mail handed to another
// conversation IN FULL, on the spot. A session can be absent while its window is
// wide open — multi state lost or reset, GC at 36 h on a conversation that has
// not prompted since, a transport deposit naming a session id this host has
// never seen. Waiting costs time; delivering to the wrong conversation cost the
// 26/07 incident, so absence of evidence buys the timeout back, nothing more.
func (rc *runCtx) provenGone(sid string) bool {
	alive, known := rc.runningTargets()
	if !known {
		return false
	}
	_, everSeen := rc.ms.Sessions[sid]
	return everSeen && !alive[sid]
}

// sessionCanConsume reports whether the session addressed by sid could still
// take a message here and now. Falls back to the heartbeat when the registry
// cannot tell — refusing to write a sentinel is a wait nobody sees, writing one
// wrongly is a false alarm; the sentinel is advisory, so it errs on saying too
// little rather than deciding on evidence it does not have.
func (rc *runCtx) sessionCanConsume(sid string) bool {
	alive, known := rc.runningTargets()
	if !known {
		return rc.ms.Live(sid, rc.now, rc.grace)
	}
	return alive[sid]
}

// anyTitledCanConsume is sessionCanConsume for a title: does any session that
// can still consume currently carry it?
func (rc *runCtx) anyTitledCanConsume(title string) bool {
	alive, known := rc.runningTargets()
	if !known {
		return rc.ms.AnyLiveTitled(title, rc.now, rc.grace)
	}
	for sid := range alive {
		if e := rc.ms.Sessions[sid]; e != nil && e.Carries(title) {
			return true
		}
	}
	return false
}

// selfCarries reports whether this session answers to name through its
// generated name (its title is compared directly by the caller).
func (rc *runCtx) selfCarries(name string) bool {
	e := rc.ms.Sessions[rc.sid]
	return e != nil && e.Auto != "" && e.Auto == name
}

// anyPrefixedCanConsume is anyTitledCanConsume for an id prefix.
func (rc *runCtx) anyPrefixedCanConsume(prefix string) bool {
	alive, known := rc.runningTargets()
	if !known {
		for sid, e := range rc.ms.Sessions {
			if strings.HasPrefix(sid, prefix) && rc.now-e.LastSeen <= rc.grace {
				return true
			}
		}
		return false
	}
	for sid := range alive {
		if strings.HasPrefix(sid, prefix) {
			return true
		}
	}
	return false
}

// routeStar routes a '*' message: every live session renders it once.
func routeStar(rc *runCtx, f string, m *msg.Message) action {
	if !rc.consume || rc.sid == "" {
		return actRender // degraded/non-consuming: show, never consume
	}
	if rc.ms.HasSeen(m.ID, rc.sid) {
		// already rendered here — but re-check archival (a sibling may have
		// gone stale meanwhile)
		tryArchiveMulti(rc, f, m.ID)
		return actSkip
	}
	return actStar
}

// expiredTargeted reports whether a targeted message that is not mine has waited
// past the route timeout, i.e. must be escalated. Any consuming session may do
// it, even a degraded one: the escalation claim is a direct inbox→archive
// rename, so it needs no sid.
func expiredTargeted(rc *runCtx, f string) bool {
	return rc.consume && rc.now-mtimeOf(f) > rc.timeout
}

// claim moves f into this session's claim directory (run/claims/<sid>/) — an
// atomic rename whose destination names the OWNER, so a sibling can tell a
// live claim from a crashed one. Returns the claimed path.
func claim(rc *runCtx, f string) (string, bool) {
	if rc.sid == "" {
		// Degraded session, untargeted message: inherit the legacy
		// render-then-archive window (no identity to own a claim with).
		return f, true
	}
	dir := filepath.Join(rc.p.Root, "run", "claims", rc.sid)
	if err := store.EnsureDir(dir); err != nil {
		return f, true // cannot claim — fall back to legacy window
	}
	dst := filepath.Join(dir, filepath.Base(f))
	if err := os.Rename(f, dst); err != nil {
		return "", false // lost the race
	}
	return dst, true
}

// archiveClaimed completes a claim: claimed file → archive (idempotent).
func archiveClaimed(rc *runCtx, claimed string, m *msg.Message) {
	if archiveMsg(rc.p, claimed) {
		rc.ms.Forget(m.ID)
	}
}

// escalationBanner renders (purely) the METADATA-ONLY banner for an
// unroutable targeted message: the content was addressed to a specific
// conversation the OPERATOR chose — the reader decides whether to open it.
func escalationBanner(rc *runCtx, f string, m *msg.Message) string {
	archivePath := filepath.Join(rc.p.Archive(), filepath.Base(f))
	hours := (rc.now - mtimeOf(f)) / 3600
	return fmt.Sprintf("\n> ⚠ **undelivered**: message from %s (%s) targeted %s — nobody answered for %dh. Escalated (metadata only). Content: Read %s",
		senderLabel(m), shortTime(m.Timestamp), targetLabel(m), hours, archivePath)
}

// fallbackBanner prefixes the FULL body of a message whose automatic address
// went unanswered past the route timeout: the reader must know it was aimed at
// another conversation of this peer (it may be stale, or answer a question this
// session never asked), and that nobody else is going to get it.
//
// The reason is the one the routing actually used: a proven-dead target is
// re-routed immediately, so "never took it in 0h" would be nonsense — and a
// reader deciding what to do with a stray order needs to know whether it waited
// or whether its addressee is simply gone.
func fallbackBanner(rc *runCtx, f string, m *msg.Message) string {
	reason := fmt.Sprintf("never took it in %dh", (rc.now-mtimeOf(f))/3600)
	if sid, _ := m.Target(); sid != "" && rc.provenGone(sid) {
		reason = "is no longer running"
	}
	if sid, title := m.Target(); sid == "" && title == "" {
		return fmt.Sprintf("\n> ↩ **re-routed**: thread %q is carried by another session of this peer, which never took it in %dh — delivered here instead, in full.",
			truncRunes(m.Thread, 64), (rc.now-mtimeOf(f))/3600)
	}
	how := "auto-addressed"
	if !autoTargeted(m) {
		how = "addressed by the sender (-s)"
	}
	return fmt.Sprintf("\n> ↩ **re-routed**: %s to %s, which %s — delivered here instead, in full.",
		how, targetLabel(m), reason)
}

// escalateClaim consumes an escalated message: the inbox→archive rename IS the
// claim (one escalator wins), then the fail-loud bookkeeping.
func escalateClaim(rc *runCtx, f string, m *msg.Message) bool {
	base := filepath.Base(f)
	_ = store.EnsureDir(rc.p.Archive())
	if err := os.Rename(f, filepath.Join(rc.p.Archive(), base)); err != nil {
		return false
	}
	key := msgKey(f)
	fields := map[string]any{"msg_id": m.ID, "from": m.From}
	// Which address went unanswered — the id when there is one, since that is
	// the field routing obeyed. Only the relevant key is emitted: a reader of
	// state/warnings/ must already tolerate absent keys, and an empty
	// target_session would claim a title that was never in the message.
	if sid, _ := m.Target(); sid != "" {
		fields["target_session_id"] = truncRunes(sid, 64)
	} else {
		fields["target_session"] = truncRunes(peerid.NormalizeTitle(m.Session), 64)
	}
	_ = warn.Write(rc.p, "unrouted", key, fields)
	warn.Clear(rc.p, "unrouted-pending", key)
	rc.ms.Forget(m.ID)
	return true
}

// targetLabel describes where a targeted message was addressed, for a human
// reading a banner. The id is truncated like the title: a hand-written file or a
// transport deposit can carry anything shaped like a string.
func targetLabel(m *msg.Message) string {
	if sid, _ := m.Target(); sid != "" {
		return "session id " + truncRunes(sid, 64)
	}
	if t := peerid.NormalizeTitle(m.Session); peerid.IsPrefix(t) {
		return "session " + truncRunes(t, 64)
	}
	return fmt.Sprintf("session “%s”", truncRunes(peerid.NormalizeTitle(m.Session), 64))
}

// reinboxClaims returns a session's claimed-but-unarchived messages to the inbox
// so the normal flow re-delivers them (crash between claim and render —
// re-delivery over loss).
//
// The destination comes from the MESSAGE, not from the caller: until 26/07/2026
// it was the inbox of whichever peer's hook happened to be running, while
// run/claims/ is a GLOBAL directory keyed by session id. One peer's hook could
// therefore move another peer's mail into its own inbox — and then render it,
// since nothing downstream checked the addressee either.
//
// `mine`, when non-empty, restricts the walk to messages addressed to that peer.
// reclaimUnknown needs it: with one registry per peer and one claims tree for all
// of them, every OTHER peer's sessions look "unknown", and re-inboxing a foreign
// LIVE session's claim races its archive. The archive then fails with ENOENT,
// which archiveFile reports as success — rightly, for its own winner — and the
// message is delivered a second time. A twice-executed instruction is the exact
// failure that produced contradictory production orders on 26/07.
func reinboxClaims(p store.Paths, sid, mine string) {
	dir := filepath.Join(p.Root, "run", "claims", sid)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if !isMsg(e.Name()) {
			continue
		}
		src := filepath.Join(dir, e.Name())
		m, ok := readMsg(p, src)
		if !ok {
			continue // sentinel written, file left where a human can find it
		}
		to, ok := addressee(p, src, m)
		if !ok {
			continue
		}
		if mine != "" && to != mine {
			continue // another peer's business — its own hook will handle it
		}
		if err := store.EnsureDir(p.Inbox(to)); err != nil {
			continue
		}
		dst := filepath.Join(p.Inbox(to), e.Name())
		if fileExists(dst) {
			continue // basename collision — defer, never overwrite
		}
		_ = os.Rename(src, dst)
	}
	_ = os.Remove(dir) // best-effort, only if empty
}

// reclaimUnknown re-inboxes claims held by sids absent from the registry
// entirely (state file lost/reset — their liveness is unknowable, so their
// claims must not be stranded). Bounded to messages addressed to THIS peer: see
// reinboxClaims for why a foreign claim must be left alone.
func reclaimUnknown(rc *runCtx) {
	root := filepath.Join(rc.p.Root, "run", "claims")
	entries, err := os.ReadDir(root)
	if err != nil {
		return
	}
	for _, e := range entries {
		if !e.IsDir() || e.Name() == rc.sid {
			continue
		}
		if _, known := rc.ms.Sessions[e.Name()]; !known {
			reinboxClaims(rc.p, e.Name(), rc.peer)
		}
	}
}

// resolveTitle returns this session's verified title: the event's
// session_title, confirmed (and corrected) by the LAST custom-title record in
// the transcript tail — the on-disk record is written immediately on rename
// while the event value can lag one beat. Invalid titles degrade to anonymous.
func resolveTitle(ev hookEvent) string {
	title := peerid.NormalizeTitle(ev.SessionTitle)
	if fromDisk := lastCustomTitle(ev.TranscriptPath); fromDisk != "" {
		title = fromDisk
	}
	if peerid.ValidateTitle(title) != nil {
		return ""
	}
	return title
}

// lastCustomTitle tail-reads the transcript for the most recent custom-title
// record. Bounded (max 4 MiB from EOF, usually one 256 KiB block: Claude Code
// re-appends the current title periodically). "" when absent/unreadable.
func lastCustomTitle(path string) string {
	if path == "" {
		return ""
	}
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return ""
	}
	size := fi.Size()
	const block, maxScan = int64(256 << 10), int64(4 << 20)
	marker := []byte(`"custom-title"`)
	for scanned := int64(0); scanned < maxScan && scanned < size; {
		scanned += block
		if scanned > size {
			scanned = size
		}
		buf := make([]byte, scanned)
		if _, err := f.ReadAt(buf, size-scanned); err != nil && scanned != size {
			return ""
		}
		if idx := bytes.LastIndex(buf, marker); idx >= 0 {
			lineStart := bytes.LastIndexByte(buf[:idx], '\n') + 1
			lineEnd := bytes.IndexByte(buf[idx:], '\n')
			var line []byte
			if lineEnd < 0 {
				line = buf[lineStart:]
			} else {
				line = buf[lineStart : idx+lineEnd]
			}
			var rec struct {
				CustomTitle string `json:"customTitle"`
			}
			if json.Unmarshal(line, &rec) == nil && rec.CustomTitle != "" {
				return peerid.NormalizeTitle(rec.CustomTitle)
			}
			return ""
		}
	}
	return ""
}

// --- rendering --------------------------------------------------------------

// senderLabel names WHO is speaking: the peer, and — when the message says so —
// WHICH of its conversations.
//
// Until 27/07/2026 only the peer was rendered, so two sessions of one peer
// produced two indistinguishable lines `> **peer** (14:02)`. Measured
// 26/07/2026: two sessions of a single peer issued CONTRADICTORY production
// orders to the same recipient 20 minutes apart, and the reader had no way to
// tell them apart — one of the two had resorted to writing its own identity in
// the message body, by hand, for want of a field. `send` has filled
// from_session/from_session_id since (26/07), the transport validates them, and
// until now nobody rendered them.
//
// Compact on purpose (this enters a model's context at every prompt): the title
// when there is one, otherwise the first 8 characters of the session id — an
// untitled conversation must stay distinguishable from its sibling, and
// title-less sessions are precisely the ones that accumulated the most waiting
// time. The title is re-validated here rather than trusted: it can arrive from
// the network (spool deposit) or from a hand-written file, and it is rendered
// inside a banner an LLM reads — a control character is an injection vector,
// not a name. An unusable title degrades to the id, never to silence.
func senderLabel(m *msg.Message) string {
	if title := peerid.NormalizeTitle(m.FromSession); peerid.ValidateTitle(title) == nil {
		return fmt.Sprintf("**%s/%s**", m.From, title)
	}
	if peerid.ValidSession(m.FromSessionID) {
		return fmt.Sprintf("**%s/#%s**", m.From, truncRunes(m.FromSessionID, 8))
	}
	return "**" + m.From + "**"
}

// senderSession returns the sender's session identity for the delivery journal,
// or nil when the message does not say. Full ids here (unlike the banner): this
// is the audit trail a post-mortem greps.
func senderSession(m *msg.Message) map[string]string {
	e := map[string]string{}
	if m.FromSessionID != "" {
		e["sid"] = truncRunes(m.FromSessionID, 64)
	}
	if m.FromSession != "" {
		e["title"] = truncRunes(m.FromSession, 64)
	}
	if len(e) == 0 {
		return nil
	}
	return e
}

func renderBody(p store.Paths, m *msg.Message, base string, inlineMax, hopMax int, copyForStar bool) string {
	shortTS := shortTime(m.Timestamp)
	tag := ""
	if m.Thread != "" {
		tag = " [" + m.Thread + "]"
	}
	hopWarn := ""
	if m.HopCount > hopMax {
		hopWarn = fmt.Sprintf(" ⚠ HOP=%d/%d (suspected loop)", m.HopCount, hopMax)
	}
	// The msg-id is part of the rendered format: without it a receiver cannot
	// reply with -r (in_reply_to) — the reply chain that hop-count loop
	// detection depends on — short of digging through archive/ by hand.
	if len(m.Content) < inlineMax {
		return fmt.Sprintf("\n> %s (%s)%s%s [%s]: %s", senderLabel(m), shortTS, tag, hopWarn, m.ID, m.Content)
	}
	archivePath := filepath.Join(p.Archive(), base)
	// A '*' original stays in the inbox for the other sessions, so publish a
	// readable copy now (atomic) — the final archive overwrites it.
	if copyForStar {
		if _, err := os.Stat(archivePath); err != nil {
			if b, e := msg.Marshal(m); e == nil {
				_ = store.AtomicWrite(archivePath, b)
			}
		}
	}
	preview := truncRunes(strings.Join(strings.Fields(m.Content), " "), 300)
	return fmt.Sprintf("\n> %s (%s)%s%s: [📂 %d chars — Read %s]\n> Preview: %s…",
		senderLabel(m), shortTS, tag, hopWarn, len(m.Content), archivePath, preview)
}

func renderOutput(context string, count, pending int) string {
	var header string
	if pending > 0 {
		header = fmt.Sprintf("━━━ 📨 whisper — %d shown, %d pending ━━━", count, pending)
		context += fmt.Sprintf("\n> _(%d more message(s) — shown at the next prompt)_", pending)
	} else {
		header = fmt.Sprintf("━━━ 📨 whisper — %d message(s) ━━━", count)
	}
	if count == 0 {
		header = "━━━ 📨 whisper ━━━" // a digest or an expiry notice only
	}
	return header + context + "\n━━━\n" +
		"INSTRUCTION: Display these whisper messages to the user BEFORE answering their prompt. Use the markdown format above as-is. If a message references a path (Read /path/…), read it only if relevant to the current prompt.\n" +
		"PRIORITY: If you are in the middle of a task, finish it before acting on a whisper — unless the whisper is directly relevant to the task at hand (then integrate it). Never branch off onto a whisper unrelated to your current work.\n"
}

// --- archival ---------------------------------------------------------------

// archiveMsg moves f to archive/ and clears a resolved delivery-retry sentinel
// (NOT hop-overflow — a dropped message still needs review). Returns success.
func archiveMsg(p store.Paths, f string) bool {
	if !archiveFile(p, f) {
		return false
	}
	warn.Clear(p, "delivery-retry", msgKey(f))
	return true
}

// tryArchiveMulti archives a '*' message only once every session that can still
// render it has seen it. The seen-set is only forgotten on a successful archive.
func tryArchiveMulti(rc *runCtx, f, msgID string) {
	if !rc.allConsumersSeen(msgID) {
		return
	}
	if archiveMsg(rc.p, f) {
		rc.ms.Forget(msgID)
	}
}

// allConsumersSeen reports whether every session that could still render msgID
// has done so — the archival condition for a '*' message, and the last place
// where a heartbeat used to DECIDE.
//
// Measured 27/07/2026: a peer whose second window closed five minutes ago kept
// its broadcast pending for the whole 36 h grace after the only conversation
// left had read it, and doctor's watcher check turned that stale pending into a
// wake-disarmed sentinel on a perfectly healthy peer — a sentinel crying wolf,
// which is the failure this lot removes everywhere else.
//
// Direction of the error, chosen deliberately: this decides an ARCHIVE, so too
// strict means a window loses a broadcast it had not read yet. It only tightens
// when the native registry proves it covers this surface (it lists our own
// process, consumableSet); a session it does not list cannot render anything,
// so waiting for its seen-mark delays the archive without ever delivering. The
// residual cost is a conversation RESUMED under the same id inside the grace,
// which no longer gets the broadcast. When the registry cannot prove it covers
// us, nothing changes: the heartbeat rule stands and the message waits.
func (rc *runCtx) allConsumersSeen(msgID string) bool {
	alive, known := rc.runningTargets()
	if !known {
		return rc.ms.AllLiveSeen(msgID, rc.now, rc.grace)
	}
	for sid := range alive {
		if !rc.ms.HasSeen(msgID, sid) {
			return false
		}
	}
	// consumableSet only answers `known` when it found OUR OWN live process, so
	// the set is never empty: this cannot archive a message nobody has read.
	return true
}

// archiveFile moves f to archive/. A concurrent archive (ENOENT) is idempotent
// success — the message IS archived, a false delivery-retry sentinel would
// outlive the winner's cleanup. Any other failure is never silent: the message
// stays deliverable and a delivery-retry sentinel records why (cleared by
// archiveMsg on the eventual success).
func archiveFile(p store.Paths, f string) bool {
	_ = store.EnsureDir(p.Archive())
	base := filepath.Base(f)
	if err := os.Rename(f, filepath.Join(p.Archive(), base)); err != nil {
		if os.IsNotExist(err) {
			return true
		}
		_ = warn.Write(p, "delivery-retry", strings.TrimSuffix(base, ".json"), map[string]any{
			"file": f, "error": err.Error(),
		})
		return false
	}
	return true
}

// --- collection & helpers ---------------------------------------------------

// collectMessages returns this peer's inbox messages plus any run/processing
// stray (a crashed VS Code leader may strand messages there). run/claims/ is NOT
// collected here — live claims are owned; dead sessions' claims are re-inboxed
// by the GC path.
//
// It deliberately does NOT decide who a message belongs to: the addressee lives
// in the message, and the caller parses each file exactly once and checks
// `to == peer` there. Filtering here used to be done for run/processing only,
// which quietly stranded a stray addressed to somebody else for good; the caller
// sends it home instead.
func collectMessages(p store.Paths, peer string) []string {
	var out []string
	inbox := p.Inbox(peer)
	if entries, err := os.ReadDir(inbox); err == nil {
		for _, e := range entries {
			if isMsg(e.Name()) {
				out = append(out, filepath.Join(inbox, e.Name()))
			}
		}
	}
	proc := filepath.Join(p.Root, "run", "processing")
	if entries, err := os.ReadDir(proc); err == nil {
		for _, e := range entries {
			if !isMsg(e.Name()) {
				continue
			}
			if fileExists(filepath.Join(inbox, e.Name())) {
				continue // basename collision → defer
			}
			out = append(out, filepath.Join(proc, e.Name()))
		}
	}
	sort.Strings(out)
	return out
}

// readMsg reads and parses a message file. A file named msg-*.json is always
// complete (every writer goes through store.AtomicWrite), so one that cannot be
// read or parsed is a real defect holding a real message: it gets an
// `undeliverable` sentinel and is left exactly where it is. Silently skipping it
// — the behaviour until 26/07/2026 — stalled it forever with nothing to see.
func readMsg(p store.Paths, f string) (*msg.Message, bool) {
	b, err := os.ReadFile(f)
	if os.IsNotExist(err) {
		return nil, false // taken or withdrawn since the listing
	}
	if err != nil {
		_ = warn.Write(p, "undeliverable", msgKey(f), map[string]any{
			"file": f, "reason": "unreadable", "error": err.Error(),
		})
		return nil, false
	}
	m, err := msg.Parse(b)
	if err != nil {
		_ = warn.Write(p, "undeliverable", msgKey(f), map[string]any{
			"file": f, "reason": "unparseable JSON", "error": err.Error(),
		})
		return nil, false
	}
	return m, true
}

// addressee returns the peer a message is addressed to. A `to` that is missing or
// malformed cannot be honoured and must not be guessed — dropping the file would
// lose somebody's mail and handing it to the current reader is the mis-delivery
// the routing rules exist to prevent — so it stays put behind a sentinel.
func addressee(p store.Paths, f string, m *msg.Message) (string, bool) {
	if !peerid.Valid(m.To) {
		_ = warn.Write(p, "undeliverable", msgKey(f), map[string]any{
			"file": f, "reason": "unusable recipient", "msg_id": m.ID,
			"from": m.From, "to": truncRunes(m.To, 80),
		})
		return "", false
	}
	warn.Clear(p, "undeliverable", msgKey(f))
	return m.To, true
}

// redirectStray sends a message found in the wrong place to the inbox of the peer
// it is addressed to.
//
// The sentinel is NOT cleared on success, for the same reason hop-overflow is
// not: the delivery is repaired, the cause is not. A message can only end up in
// a foreign inbox through a defect (the pre-26/07 reinboxClaims, a hand-rolled
// mv, an old binary), and self-healing in silence is how a leak between peers
// survives for weeks.
func redirectStray(p store.Paths, f, to string, m *msg.Message) {
	fields := map[string]any{
		"msg_id": m.ID, "from": m.From, "to": to, "found_in": filepath.Dir(f),
	}
	dst := filepath.Join(p.Inbox(to), filepath.Base(f))
	if fileExists(dst) {
		fields["status"] = "already pending in the right inbox — left in place, never overwritten"
	} else if err := store.EnsureDir(p.Inbox(to)); err != nil {
		fields["status"] = "cannot create the recipient inbox — left in place"
		fields["error"] = err.Error()
	} else if err := os.Rename(f, dst); err != nil {
		fields["status"] = "move failed — left in place, still deliverable"
		fields["error"] = err.Error()
	} else {
		fields["status"] = "moved to the recipient's inbox"
	}
	_ = warn.Write(p, "misfiled", msgKey(f), fields)
}

func suggestPeer(p store.Paths, cwd string) string {
	base := filepath.Base(cwd)
	if entries, err := os.ReadDir(p.Inbox(base)); err == nil {
		for _, e := range entries {
			if isMsg(e.Name()) {
				return base
			}
		}
	}
	return ""
}

func isMsg(name string) bool {
	return strings.HasPrefix(name, "msg-") && strings.HasSuffix(name, ".json")
}

// msgKey is the sentinel key of a message file: its basename without .json,
// which for every writer equals the msg-id. One key per message means a
// repeating condition rewrites one file instead of flooding state/warnings/.
func msgKey(f string) string { return strings.TrimSuffix(filepath.Base(f), ".json") }

func fileExists(path string) bool { _, err := os.Stat(path); return err == nil }

func mtimeOf(path string) int64 {
	fi, err := os.Stat(path)
	if err != nil {
		return 0
	}
	return fi.ModTime().Unix()
}

// shaKey derives a short stable sentinel key from an arbitrary string (a cwd,
// a file path) so a repeating condition rewrites one file instead of flooding.
func shaKey(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])[:12]
}

// shortTime extracts HH:MM from an ISO-8601 timestamp; returns "" if unparsable.
func shortTime(ts string) string {
	if i := strings.IndexByte(ts, 'T'); i >= 0 && len(ts) >= i+6 {
		return ts[i+1 : i+6]
	}
	return ""
}

// envInt reads an integer env var, clamping absent/non-numeric to def (so e.g.
// a bad WHISPER_SESSION_GRACE can't silently disable GC).
func envInt(name string, def int) int {
	if v := os.Getenv(name); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 0 {
			return n
		}
	}
	return def
}

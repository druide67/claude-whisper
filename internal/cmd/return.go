package cmd

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/druide67/claude-whisper/internal/msg"
	"github.com/druide67/claude-whisper/internal/multi"
	"github.com/druide67/claude-whisper/internal/peerid"
	"github.com/druide67/claude-whisper/internal/store"
	"github.com/druide67/claude-whisper/internal/warn"
)

// Return implements `whisper return <msg-id> [reason]`: this session was given a
// message that is plainly meant for another conversation of the same project,
// and hands it back instead of acting on it.
//
// Why the bus needs this at all: routing is best-effort by construction (a
// peer-level message goes to whoever prompts first, and an automatic reply
// target can expire), so mis-delivery inside ONE peer stays possible. Measured
// 26/07/2026: two sessions of a single peer issued contradictory production
// orders to the same recipient 20 minutes apart, because the answer meant for
// one had been consumed by the other. The reader is the only party that can
// tell — it is the one holding the text.
//
// Two rules, both from the peer that lived that incident:
//   - the returner is EXCLUDED from the next round (returned_by). Putting the
//     message back for everyone means the most active session takes it again at
//     its next prompt, in a loop, while the intended conversation never sees it;
//   - when every session that could consume has handed it back, it is for
//     nobody: a `returned-unclaimed` sentinel raises it to a human instead of
//     letting it circle.
//
// It is deliberately a manual verb. Nothing here guesses whether a message was
// mis-delivered — the session says so, and says why (the reason lands in
// state/delivery.log, never in the message).
func Return(args []string) int {
	if len(args) == 0 {
		return errf(1, "Usage: whisper return <msg-id> [reason]")
	}
	id := args[0]
	reason := strings.TrimSpace(strings.Join(args[1:], " "))
	if !peerid.ValidMsgID(id) {
		return errf(1, "Error: whisper return expects a msg-<ts>-<hex> id (got: %s)", id)
	}

	peer := readSelfPeer()
	if peer == "" {
		return errf(1, "Error: not initialized here — run whisper return from the project directory holding .whisper-peer.")
	}
	// An identity we cannot prove is fatal, not degradable: handing a message
	// back without recording WHO returned it would put it in front of this very
	// session again at the next prompt (see returned_by), which is the loop this
	// command exists to break.
	sid := os.Getenv("CLAUDE_CODE_SESSION_ID")
	if !peerid.ValidSession(sid) {
		return errf(1, "Error: whisper return needs a session identity (CLAUDE_CODE_SESSION_ID) — without it the message would be offered right back to this session. Run it from inside a Claude Code conversation.")
	}

	p := store.New()
	// Same lock the hook takes for this peer: a return races the delivery of the
	// very message it is about.
	if release, err := store.Lock(p.MultiState(peer)); err == nil {
		defer release()
	}

	base := id + ".json"
	src, m, code := findReturnable(p, peer, sid, base)
	if code != 0 {
		return code
	}
	if m.To != peer {
		return errf(1, "Error: %s is addressed to %q, not to this project — nothing to hand back.", id, truncRunes(m.To, 64))
	}
	// A '*' broadcast has no other addressee to hand it back to, and skipping it
	// would strand it: archival waits for every live session to have seen it.
	if m.Session == peerid.Broadcast {
		return errf(1, "Error: %s is a broadcast (-s '*') — it is addressed to every session, so there is nobody to hand it back to.", id)
	}

	already := false
	for _, s := range m.ReturnedBy {
		if s == sid {
			already = true
		}
	}
	if !already {
		m.ReturnedBy = append(m.ReturnedBy, sid)
	}
	b, err := msg.Marshal(m)
	if err != nil {
		return errf(1, "Error: whisper return: marshal %s: %v", id, err)
	}
	dst := filepath.Join(p.Inbox(peer), base)
	if err := store.AtomicWrite(dst, b); err != nil {
		return errf(1, "Error: whisper return: %s stays where it is: %v", id, err)
	}
	// Only now, and only if it came from somewhere else: the message exists in
	// the inbox before it stops existing anywhere else (a crash in between
	// leaves a stale archive copy, which the next archival overwrites — never a
	// lost message).
	if src != dst {
		_ = os.Remove(src)
	}

	journal(p, map[string]any{
		"ev": "return", "sid": sid, "peer": peer, "msg_id": id,
		"from": m.From, "reason": truncRunes(reason, 200),
	})

	orphan := flagUnclaimedReturn(p, multi.Load(p.MultiState(peer)), peer, sid, dst, m)
	fmt.Printf("↩ whisper: %s handed back — this session will not be offered it again.\n", id)
	if orphan {
		fmt.Printf("⚠️  every conversation of %q has now returned it: flagged for a human (whisper doctor).\n", peer)
	}
	return 0
}

// findReturnable locates a message this session may hand back, wherever the
// delivery left it: still pending, already archived (the normal case — delivery
// archives before the model reads), or claimed by this very session (a crash
// between claim and render). Never another session's claim: that message is
// being delivered right now, and stealing it would deliver it twice.
func findReturnable(p store.Paths, peer, sid, base string) (string, *msg.Message, int) {
	candidates := []string{
		filepath.Join(p.Inbox(peer), base),
		filepath.Join(p.Archive(), base),
		filepath.Join(p.Root, "run", "claims", sid, base),
	}
	for _, f := range candidates {
		b, err := os.ReadFile(f)
		if err != nil {
			continue
		}
		m, err := msg.Parse(b)
		if err != nil {
			return "", nil, errf(1, "Error: %s is on disk but unparseable — left untouched for a human: %s", base, f)
		}
		return f, m, 0
	}
	return "", nil, errf(1, "Error: no message %s in this peer's inbox or archive (already cleaned? wrong id?).", strings.TrimSuffix(base, ".json"))
}

// flagUnclaimedReturn raises (or clears) the `returned-unclaimed` sentinel: has
// EVERY session able to consume handed this message back? Then it is for
// nobody, and a human must look — a message that keeps being handed around is
// exactly the failure mode this whole mechanism is meant to end.
func flagUnclaimedReturn(p store.Paths, ms *multi.State, peer, self, f string, m *msg.Message) bool {
	now := time.Now().Unix()
	grace := int64(envInt("WHISPER_SESSION_GRACE", 129600))
	candidates := consumableSessions(ms, now, grace, self)
	returned := map[string]bool{}
	for _, s := range m.ReturnedBy {
		returned[s] = true
	}
	for _, sid := range candidates {
		if !returned[sid] {
			warn.Clear(p, "returned-unclaimed", msgKey(f))
			return false
		}
	}
	if len(candidates) == 0 {
		return false // nothing to compare against: the wait is the normal one
	}
	sort.Strings(candidates)
	_ = warn.Write(p, "returned-unclaimed", msgKey(f), map[string]any{
		"msg_id": m.ID, "from": m.From, "peer": peer,
		"returned_by": candidates,
		"detail":      "every conversation able to consume handed this message back — nobody here is its addressee",
	})
	return true
}

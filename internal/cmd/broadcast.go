package cmd

import (
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/druide67/claude-whisper/internal/peerid"
	"github.com/druide67/claude-whisper/internal/store"
)

// Broadcast implements: whisper broadcast [-t thread] [-f from] [-p normal|urgent] [-s '*'] [--until when] [--replace] <message>.
// Sends to every registered peer except the sender and the retired ones; a
// dormant peer gets it later, in a digest.
func Broadcast(args []string) int {
	var o sendOpts
	rest, err := parseSendFlags(args, &o)
	if err != nil {
		return errf(1, "%v", err)
	}
	if len(rest) < 1 {
		return errf(1, "Usage: whisper broadcast [-t thread] [-f from] [-p normal|urgent] [-s '*'] [--until 3d|2006-01-02] [--replace] <message>")
	}
	// -s and -r used to be parsed and then silently dropped: a broadcast sent
	// with a session target reached every peer WITHOUT the target, and the
	// sender had no way to know. A flag that changes the addressing must never
	// evaporate. '*' is the one session target that composes with a broadcast
	// (every live session of every peer), so it passes through; anything else is
	// refused rather than quietly demoted.
	if o.session != "" && o.session != peerid.Broadcast {
		return errf(1, "Error: broadcast cannot aim at one session (-s %q): a title belongs to one peer, and every other peer would then wait 8h before escalating.\n       Use whisper send -s %q <peer> \"…\" for that conversation, or -s '*' to reach every live session of every peer.", o.session, o.session)
	}
	if o.replyTo != "" {
		return errf(1, "Error: broadcast has no parent message (-r %s): a hop chain follows one conversation.\n       Reply with whisper send -r %s <peer> \"…\".", o.replyTo, o.replyTo)
	}
	if o.replace && o.thread == "" {
		return errf(1, "Error: --replace needs -t <thread>: it retires your earlier pending announcements of that thread.")
	}
	now := time.Now()
	expires := ""
	if o.until != "" {
		t, err := parseUntil(o.until, now)
		if err != nil {
			return errf(1, "Error: %v", err)
		}
		expires = t.UTC().Format(time.RFC3339)
	}
	if a := strayFlag(rest); a != "" {
		return errf(1, "Error: %q would be sent as text. Flags go before the message, with a space (--until 3d); quote the message if the word belongs to it.", a)
	}
	content := strings.Join(rest, " ")
	if content == "" {
		return errf(1, "Error: message cannot be empty.")
	}
	p := store.New()
	from := o.from
	if from == "" {
		var cwdPeer string
		if from, cwdPeer = selfPeer(p); cwdPeer != "" {
			fmt.Printf("ℹ️  whisper broadcast: signed %s (this session's peer), not %s (the current directory's). Pass -f to override.\n", from, cwdPeer)
		}
		if o.outsider = from != "" && outsider(p); o.outsider {
			fmt.Printf("⚠️  whisper broadcast: signed %s (the current directory's peer), but this session was not started in its project: replies go to %s's sessions, not here.\n", from, from)
		}
	}
	if !peerid.Valid(from) {
		return errf(1, "Error: not initialized. Run whisper init or use --from.")
	}

	pf, err := p.ReadPeers()
	if err != nil {
		return errf(1, "Error: read peers.json: %v", err)
	}
	sent, refused, dormant, replaced := 0, 0, 0, 0
	for _, id := range pf.SortedIDs() {
		if id == from {
			continue
		}
		var old []string
		if o.replace {
			old = supersedable(p, id, from, o.thread) // listed before the new one lands
		}
		// A retired peer (its instance will never run again) stays in the
		// registry for the record but is skipped by broadcasts — otherwise
		// every broadcast keeps piling unread messages in a dead inbox.
		if isRetired(p, pf, id) {
			replaced += retireOld(p, id, from, o.thread, old)
			continue
		}
		// broadcast targets are registered by definition, so --force semantics
		// are irrelevant; reuse the single send path for consistency.
		_, aside := dormantFor(p, id, pf.Peers[id], now)
		code := sendMessage(p, id, from, content, sendOpts{
			thread: o.thread, from: from, priority: o.priority, session: o.session, force: true,
			broadcast: true, aside: aside, expires: expires, outsider: o.outsider,
		})
		if code == 0 {
			if aside {
				dormant++
			} else {
				sent++
			}
			replaced += retireOld(p, id, from, o.thread, old)
		} else {
			refused++
		}
	}
	if expires != "" {
		t, _ := time.Parse(time.RFC3339, expires)
		fmt.Printf("⏳ valid until %s\n", t.Local().Format("2006-01-02 15:04"))
	}
	if dormant > 0 {
		fmt.Printf("💤 %d dormant peer(s): they get a digest at their next prompt.\n", dormant)
	}
	if replaced > 0 {
		fmt.Printf("♻️  %d earlier pending announcement(s) of thread %q withdrawn to the archive.\n", replaced, o.thread)
	}
	if refused > 0 {
		// A refused send (duplicate window, tripped circuit breaker) used to be
		// counted as a success: "→ 5 peer(s)" while 2 of them got nothing. The
		// count now excludes them and the exit code says the broadcast was
		// partial — a message that did not go out must be visible.
		fmt.Printf("📡 whisper broadcast → %d peer(s), %d NOT reached\n", sent, refused)
		fmt.Fprintf(os.Stderr, "⚠️  whisper broadcast: %d peer(s) were refused (reasons above) — this broadcast is partial.\n", refused)
		return 1
	}
	fmt.Printf("📡 whisper broadcast → %d peer(s)\n", sent)
	return 0
}

// retireOld withdraws a peer's superseded announcements and journals them.
func retireOld(p store.Paths, to, from, thread string, files []string) int {
	unread, read := withdraw(p, to, files)
	if len(unread)+len(read) > 0 {
		e := map[string]any{"ev": "replace", "peer": to, "from": from, "thread": thread, "replaced": unread}
		if len(read) > 0 {
			e["replaced_read"] = read
		}
		journal(p, e)
	}
	return len(unread)
}

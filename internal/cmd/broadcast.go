package cmd

import (
	"fmt"
	"os"
	"strings"

	"github.com/druide67/claude-whisper/internal/peerid"
	"github.com/druide67/claude-whisper/internal/store"
)

// Broadcast implements: whisper broadcast [-t thread] [-f from] [-p normal|urgent] [-s '*'] <message>.
// Sends to every registered peer except the sender.
func Broadcast(args []string) int {
	var o sendOpts
	rest, err := parseSendFlags(args, &o)
	if err != nil {
		return errf(1, "%v", err)
	}
	if len(rest) < 1 {
		return errf(1, "Usage: whisper broadcast [-t thread] [-f from] [-p normal|urgent] [-s '*'] <message>")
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
	}
	if !peerid.Valid(from) {
		return errf(1, "Error: not initialized. Run whisper init or use --from.")
	}

	pf, err := p.ReadPeers()
	if err != nil {
		return errf(1, "Error: read peers.json: %v", err)
	}
	sent, refused := 0, 0
	for _, id := range pf.SortedIDs() {
		if id == from {
			continue
		}
		// A retired peer (its instance will never run again) stays in the
		// registry for the record but is skipped by broadcasts — otherwise
		// every broadcast keeps piling unread messages in a dead inbox.
		if r, ok := pf.Peers[id]["retired"].(bool); ok && r {
			continue
		}
		// broadcast targets are registered by definition, so --force semantics
		// are irrelevant; reuse the single send path for consistency.
		code := sendMessage(p, id, from, content, sendOpts{
			thread: o.thread, from: from, priority: o.priority, session: o.session, force: true,
		})
		if code == 0 {
			sent++
		} else {
			refused++
		}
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

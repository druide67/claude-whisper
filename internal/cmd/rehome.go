package cmd

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/druide67/claude-whisper/internal/msg"
	"github.com/druide67/claude-whisper/internal/peerid"
	"github.com/druide67/claude-whisper/internal/store"
)

// Rehome implements: whisper rehome <wrong-peer> <correct-peer> [--yes].
// Moves every message from inbox/<wrong> to inbox/<correct>, rewriting each
// message's `to` field, then removes the emptied source dir. The target must
// be a registered peer (else you'd just recreate an orphan).
func Rehome(args []string) int {
	yes := false
	var pos []string
	for _, a := range args {
		if a == "--yes" || a == "-y" {
			yes = true
		} else {
			pos = append(pos, a)
		}
	}
	if len(pos) != 2 {
		return errf(1, "Usage: whisper rehome <wrong-peer> <correct-peer> [--yes]")
	}
	wrong, correct := pos[0], pos[1]
	if !peerid.Valid(wrong) || !peerid.Valid(correct) {
		return errf(1, "Error: peer-ids must be alphanumeric + dash.")
	}
	if wrong == correct {
		return errf(1, "Error: source and target are the same peer.")
	}

	p := store.New()
	pf, err := p.ReadPeers()
	if err != nil {
		return errf(1, "Error: read peers.json: %v", err)
	}
	if !pf.IsRegistered(correct) {
		return errf(1, "Error: target peer %q is not registered (whisper init it first).", correct)
	}
	if isRetired(p, pf, correct) {
		return errf(1, "Error: target peer %q is retired (whisper peer %s restore).", correct, correct)
	}

	srcDir := p.Inbox(wrong)
	aside := msgFiles(p.Dormant(wrong)) // announcements it never got a digest of
	if _, err := os.ReadDir(srcDir); err != nil && len(aside) == 0 {
		return errf(1, "Error: no inbox for %q (%v).", wrong, err)
	}
	msgs := append(msgFiles(srcDir), aside...)
	if len(msgs) == 0 {
		return errf(1, "Nothing to rehome: inbox/%s has no messages.", wrong)
	}

	if !yes {
		fmt.Printf("About to move %d message(s) from inbox/%s → inbox/%s (rewriting .to). Re-run with --yes.\n", len(msgs), wrong, correct)
		return 0
	}

	moved := 0
	for _, f := range msgs {
		dst := p.Inbox(correct)
		if _, remote := pf.Peers[correct]["transport"]; filepath.Dir(f) == p.Dormant(wrong) && !remote {
			dst = p.Dormant(correct)
		}
		b, err := os.ReadFile(f)
		if err != nil {
			continue
		}
		m, err := msg.Parse(b)
		if err != nil {
			continue
		}
		m.To = correct
		out, err := msg.Marshal(m)
		if err != nil {
			continue
		}
		if store.AtomicWrite(filepath.Join(dst, filepath.Base(f)), out) == nil {
			_ = os.Remove(f)
			moved++
		}
	}
	// remove now-empty source dir (best-effort)
	_ = os.Remove(srcDir)
	_ = os.Remove(p.Dormant(wrong))
	fmt.Printf("🏠 whisper rehome: moved %d message(s) inbox/%s → inbox/%s.\n", moved, wrong, correct)
	return 0
}

package cmd

import (
	"fmt"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/druide67/claude-whisper/internal/multi"
	"github.com/druide67/claude-whisper/internal/peerid"
	"github.com/druide67/claude-whisper/internal/store"
)

// peerHolder picks the ONE running session of a peer that takes the mail no
// address settles: the designated holder when it runs, else the oldest running
// session. `exclude` (a message's author) is never a candidate. "" = nobody.
func peerHolder(ms *multi.State, alive map[string]bool, exclude string) string {
	var cands []string
	for sid := range alive {
		if sid != exclude && alive[sid] && ms.Sessions[sid] != nil {
			cands = append(cands, sid)
		}
	}
	sort.Slice(cands, func(i, j int) bool {
		a, b := ms.Sessions[cands[i]].FirstSeen, ms.Sessions[cands[j]].FirstSeen
		if a != b {
			return a < b
		}
		return cands[i] < cands[j]
	})
	for _, sid := range cands {
		if (ms.HolderSID != "" && sid == ms.HolderSID) || (ms.HolderTitle != "" && ms.Sessions[sid].Title == ms.HolderTitle) {
			return sid
		}
	}
	if len(cands) == 0 {
		return ""
	}
	return cands[0]
}

// holderLabel names a session the way a banner shows it: its title, else '#' +
// the start of its id.
func holderLabel(ms *multi.State, sid string) string {
	if e := ms.Sessions[sid]; e != nil && e.NameOf() != "" {
		return fmt.Sprintf("%q", e.NameOf())
	}
	return "'#" + truncRunes(sid, 8) + "'"
}

// Holder implements: whisper holder [--peer P] [<title>|'#idprefix'|me|--clear]
func Holder(args []string) int {
	p := store.New()
	peer, cwdPeer := selfPeer(p)
	arg := ""
	for i := 0; i < len(args); i++ {
		switch {
		case args[i] == "--peer" && i+1 < len(args):
			peer, cwdPeer = args[i+1], ""
			i++
		case args[i] == "-h" || args[i] == "--help":
			fmt.Println("Usage: whisper holder [--peer P] [<title> | '#idprefix' | me | --clear]")
			return 0
		default:
			arg = args[i]
		}
	}
	if !peerid.Valid(peer) {
		return errf(1, "Error: no peer here (.whisper-peer) — pass --peer <peer-id>.")
	}
	if cwdPeer != "" {
		if arg != "" && arg != "me" {
			return errf(1, "Error: this session belongs to %s, the current directory to %s. Say which mailbox: --peer %s or --peer %s.", peer, cwdPeer, peer, cwdPeer)
		}
		fmt.Printf("ℹ️  whisper holder: %s (this session's peer), not %s (the current directory's).\n", peer, cwdPeer)
	}
	if arg != "" {
		if code := designateHolder(p, peer, arg); code != 0 {
			return code
		}
	}
	ms := multi.Load(p.MultiState(peer))
	now := time.Now().Unix()
	grace := int64(envInt("WHISPER_SESSION_GRACE", 129600))
	switch {
	case ms.HolderTitle != "":
		fmt.Printf("designated holder of %s: session %q\n", peer, ms.HolderTitle)
	case ms.HolderSID != "":
		fmt.Printf("designated holder of %s: session '#%s'\n", peer, truncRunes(ms.HolderSID, 8))
	default:
		fmt.Printf("no designated holder for %s: the oldest running session takes its unaddressed mail\n", peer)
	}
	alive, known := provenRunning(ms, now, grace)
	if !known {
		fmt.Println("right now: cannot tell which sessions are running — the first one to prompt takes it")
		return 0
	}
	if h := peerHolder(ms, alive, ""); h != "" {
		fmt.Printf("right now: %s takes it\n", holderLabel(ms, h))
	} else {
		fmt.Println("right now: no session is running — the mail waits")
	}
	return 0
}

func designateHolder(p store.Paths, peer, arg string) int {
	release, err := store.Lock(p.MultiState(peer))
	if err != nil {
		return errf(1, "Error: cannot lock the session registry of %s: %v", peer, err)
	}
	defer release()
	ms := multi.Load(p.MultiState(peer))
	target := peerid.NormalizeTitle(arg)
	switch {
	case arg == "--clear":
		ms.HolderTitle, ms.HolderSID = "", ""
	case arg == "me":
		sid := strings.TrimSpace(os.Getenv("CLAUDE_CODE_SESSION_ID"))
		e := ms.Sessions[sid]
		if !peerid.ValidSession(sid) || e == nil {
			return errf(1, "Error: \"me\" needs to run inside a session of %s that has prompted at least once.", peer)
		}
		ms.HolderTitle, ms.HolderSID = e.Title, ""
		if e.Title == "" {
			ms.HolderSID = sid
		}
	case peerid.IsPrefix(target):
		var hits []string
		for sid := range ms.Sessions {
			if strings.HasPrefix(sid, peerid.PrefixOf(target)) {
				hits = append(hits, sid)
			}
		}
		if len(hits) != 1 {
			return errf(1, "Error: %s matches %d known sessions of %s, it must match exactly one.", target, len(hits), peer)
		}
		ms.HolderTitle, ms.HolderSID = "", hits[0]
	default:
		if err := peerid.ValidateTitle(target); err != nil {
			return errf(1, "Error: holder: %v", err)
		}
		ms.HolderTitle, ms.HolderSID = target, ""
	}
	if err := multi.Save(p.MultiState(peer), ms); err != nil {
		return errf(1, "Error: cannot save the session registry of %s: %v", peer, err)
	}
	return 0
}

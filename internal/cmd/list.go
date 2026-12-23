package cmd

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/druide67/claude-whisper/internal/multi"
	"github.com/druide67/claude-whisper/internal/store"
)

// List implements: whisper list [--sessions]. Shows each peer with its pending
// inbox count and its cwd (local) or transport type (remote). --sessions adds
// each peer's sessions with their titles (the addressable identities) —
// untitled sessions are listed with the '#' id prefix that reaches them, and so
// are the ones whose window is closed.
func List(args []string) int {
	showSessions := false
	for _, a := range args {
		if a == "--sessions" {
			showSessions = true
		}
	}
	p := store.New()
	pf, err := p.ReadPeers()
	if err != nil {
		return errf(1, "Error: read peers.json: %v", err)
	}
	ids := pf.SortedIDs()
	if len(ids) == 0 {
		fmt.Println("No peers registered. Run whisper init <peer-id>.")
		return 0
	}
	now := time.Now().Unix()
	grace := int64(envInt("WHISPER_SESSION_GRACE", 129600))
	for _, id := range ids {
		e := pf.Peers[id]
		loc := "—"
		if tr, ok := e["transport"].(map[string]any); ok {
			if t, _ := tr["type"].(string); t != "" {
				loc = "transport:" + t
			}
		} else if cwd, _ := e["cwd"].(string); cwd != "" {
			loc = collapseHome(cwd)
		}
		if s := peerState(p, id, e, time.Now()); s != "" {
			loc += "   (" + s + ")"
		}
		fmt.Printf("%-24s %3d pending   %s\n", id, pendingCount(p, id), loc)
		if showSessions {
			ms := multi.Load(p.MultiState(id))
			titled, anonymous, anonClosed := listedSessions(ms, now, grace)
			holderSID := ""
			alive, known := provenRunning(ms, now, grace)
			if known && len(alive) > 1 {
				holderSID = peerHolder(ms, alive, "")
			}
			const holderMark = " — holder: takes the unaddressed mail"
			for _, s := range titled {
				if s.running {
					mark := ""
					if e := ms.Sessions[holderSID]; e != nil && e.Title == s.title {
						mark = holderMark
					}
					fmt.Printf("    └ session %q%s\n", s.title, mark)
					continue
				}
				fmt.Printf("    └ session %q — CLOSED window (heartbeat only, no live process): -s will not reach it\n", s.title)
			}
			// An untitled session is addressable by the start of its id — the
			// same '#…' label the hook renders for it.
			var untitled []string
			for sid, e := range ms.Sessions {
				if e.Title == "" && now-e.LastSeen <= grace && (!known || alive[sid]) {
					untitled = append(untitled, sid)
				}
			}
			sort.Strings(untitled)
			for _, sid := range untitled {
				mark := ""
				if sid == holderSID {
					mark = holderMark
				}
				by := "-s '#" + truncRunes(sid, 8) + "'"
				if a := ms.Sessions[sid].Auto; a != "" { // assigned at its next prompt otherwise
					by = "-s " + a + " or " + by
				}
				fmt.Printf("    └ untitled session — reachable with: %s%s\n", by, mark)
			}
			for _, line := range rememberedNames(ms, now, grace) {
				fmt.Println(line)
			}
			if anonClosed > 0 {
				fmt.Printf("    └ %d untitled session(s) with a CLOSED window — -s will not reach them\n", anonClosed)
			}
			_ = anonymous
		}
	}
	return 0
}

// listedSession is one addressable identity as `--sessions` shows it: the title
// and whether a Claude Code process still holds it.
type listedSession struct {
	title   string
	running bool
}

// listedSessions summarizes one peer's sessions for the discovery command:
// titles (sorted — map order must not leak into output), each flagged with
// whether it can still be reached, plus the anonymous count and how many of
// those are closed.
//
// Discovery and routing have to answer the SAME question. This listing was
// built on multi.LiveTitles — the heartbeat alone, 36 h — while `send` proves a
// live process before it believes a title is reachable (provenRunning, shared
// with delivery). So an operator read `└ session "Ops"` here, ran
// `whisper send -s Ops` ten seconds later, and got "no live session of … is
// titled "Ops" — the message will wait": two opposite answers from one binary,
// and the wrong one came from the tool the README points at for CHOOSING a
// target.
//
// A closed window is MARKED, never dropped: a session that vanishes from the
// listing is a support call ("my session is gone"), a session that carries its
// state is an answer. Unknown stays unmarked — when no Claude Code process is
// visible at all, provenRunning says "cannot tell" (known=false) and the
// heartbeat is all there is, exactly as everywhere else on this bus.
//
// The registry is re-read per peer (provenRunning walks it): `list` is an
// operator command, not the hook, so the few extra directory reads buy an
// answer that matches what `send` will do.
func listedSessions(ms *multi.State, now, grace int64) (titled []listedSession, anonymous, anonClosed int) {
	alive, known := provenRunning(ms, now, grace)
	byTitle := map[string]bool{}
	for sid, e := range ms.Sessions {
		if now-e.LastSeen > grace {
			continue
		}
		running := !known || alive[sid]
		if e.Title == "" {
			anonymous++
			if !running {
				anonClosed++
			}
			continue
		}
		// Two sessions may share one title: it is reachable as soon as ONE of
		// them is running, which is the same test routeByTitle applies.
		byTitle[e.Title] = byTitle[e.Title] || running
	}
	for t, running := range byTitle {
		titled = append(titled, listedSession{title: t, running: running})
	}
	sort.Slice(titled, func(i, j int) bool { return titled[i].title < titled[j].title })
	return titled, anonymous, anonClosed
}

func pendingCount(p store.Paths, peer string) int {
	entries, err := os.ReadDir(p.Inbox(peer))
	if err != nil {
		return 0
	}
	n := 0
	for _, e := range entries {
		if isMsg(e.Name()) {
			n++
		}
	}
	return n
}

func collapseHome(path string) string {
	if home, err := os.UserHomeDir(); err == nil && strings.HasPrefix(path, home) {
		return "~" + strings.TrimPrefix(path, home)
	}
	return filepath.Clean(path)
}

// rememberedNames lists the titles whose last carrier has left the session
// registry but not the name memory: -s still queues for them.
func rememberedNames(ms *multi.State, now, grace int64) []string {
	var out []string
	for name, n := range ms.Names {
		if n == nil || strings.HasPrefix(name, "~") {
			continue
		}
		if e := ms.Sessions[n.SID]; e != nil && now-e.LastSeen <= grace {
			continue // still in the registry: listed above
		}
		out = append(out, fmt.Sprintf("    └ session %q — window closed %dd ago, name remembered: -s still queues for it", name, (now-n.At)/86400))
	}
	sort.Strings(out)
	return out
}

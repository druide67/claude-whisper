package cmd

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/druide67/claude-whisper/internal/peerid"
	"github.com/druide67/claude-whisper/internal/store"
)

var transportTypeRe = regexp.MustCompile(`^[a-z0-9-]+$`)

// Init implements:
//
//	whisper init <peer-id> [project-dir] [--no-wake]
//	whisper init <peer-id> --transport <type> [--ssh-alias X] [--key-path Y]
//
// Local mode registers a project peer (peers.json + inbox + .whisper-peer) and
// installs the two hooks in ~/.claude/settings.json: UserPromptSubmit (delivery)
// and Stop (autonomous wake, unless --no-wake). Transport mode registers a
// remote peer (pointer only, no cwd, no hook) whose inbox is drained by
// `whisper spool-server` over SSH.
func Init(args []string) int {
	const usage = "Usage: whisper init <peer-id> [project-dir] [--no-wake] | <peer-id> --transport <type> [--ssh-alias X] [--key-path Y]"
	if len(args) == 0 {
		return errf(1, usage)
	}
	if args[0] == "-h" || args[0] == "--help" {
		fmt.Println(usage)
		return 0
	}
	peer := args[0]
	if !peerid.Valid(peer) {
		return errf(1, "Error: peer-id must start with a letter or digit and contain only letters, digits, and dashes (got: %s)", peer)
	}

	var transportType, sshAlias, keyPath, projectDir string
	noWake := false
	rest := args[1:]
	for i := 0; i < len(rest); i++ {
		switch rest[i] {
		case "--no-wake":
			noWake = true
		case "--transport":
			if i+1 >= len(rest) || isFlag(rest[i+1]) {
				return errf(1, "Error: --transport needs a type")
			}
			transportType = rest[i+1]
			i++
		case "--ssh-alias":
			if i+1 >= len(rest) || isFlag(rest[i+1]) {
				return errf(1, "Error: --ssh-alias needs a value")
			}
			sshAlias = rest[i+1]
			i++
		case "--key-path":
			if i+1 >= len(rest) || isFlag(rest[i+1]) {
				return errf(1, "Error: --key-path needs a value")
			}
			keyPath = rest[i+1]
			i++
		default:
			if projectDir == "" && !isFlag(rest[i]) {
				projectDir = rest[i]
			}
		}
	}

	p := store.New()
	now := time.Now()

	if transportType != "" {
		if !transportTypeRe.MatchString(transportType) {
			return errf(1, "Error: --transport type must be lowercase alphanumeric/dash (got: %s)", transportType)
		}
		if err := store.EnsureDir(p.Inbox(peer)); err != nil {
			return errf(1, "Error: create inbox: %v", err)
		}
		if err := p.UpdatePeers(func(pf *store.PeersFile) {
			pf.RegisterTransport(peer, transportType, sshAlias, keyPath, now)
		}); err != nil {
			return errf(1, "Error: write peers.json: %v", err)
		}
		fmt.Printf("📡 Transport peer registered: %s (transport=%s)\n", peer, transportType)
		fmt.Printf("   Inbox: %s\n", p.Inbox(peer))
		fmt.Println("   Remote peer: no .whisper-peer, no hook. Drained by `whisper spool-server` over SSH.")
		return 0
	}

	// --- local project peer ---
	if projectDir == "" {
		projectDir, _ = os.Getwd()
	}
	if err := store.EnsureDir(p.Inbox(peer)); err != nil {
		return errf(1, "Error: create inbox: %v", err)
	}
	if err := p.UpdatePeers(func(pf *store.PeersFile) {
		pf.RegisterLocal(peer, projectDir, now)
	}); err != nil {
		return errf(1, "Error: write peers.json: %v", err)
	}
	if err := os.WriteFile(filepath.Join(projectDir, ".whisper-peer"), []byte(peer+"\n"), 0o644); err != nil {
		return errf(1, "Error: write .whisper-peer: %v", err)
	}

	hookStatus := installHook(p)
	wakeStatusLine := "not installed (--no-wake)"
	if !noWake {
		wakeStatusLine = installWakeHook(p)
	}

	fmt.Printf("📡 Whisper initialized: %s\n", peer)
	fmt.Printf("   Project: %s\n", collapseHome(projectDir))
	fmt.Printf("   Delivery hook (UserPromptSubmit): %s\n", hookStatus)
	fmt.Printf("   Wake hook (Stop): %s\n", wakeStatusLine)
	if !noWake {
		fmt.Println("   → Autonomous wake is armed: a message arriving between two prompts wakes")
		fmt.Println("     this conversation instead of waiting for one. Disable: whisper wake off")
	}
	return 0
}

func isFlag(s string) bool { return len(s) > 0 && s[0] == '-' }

// installHook upserts the UserPromptSubmit hook — the delivery path.
func installHook(p store.Paths) string {
	return upsertHook(p, "UserPromptSubmit", "check-inbox", nil)
}

// installWakeHook upserts the Stop hook — autonomous wake.
//
// The block's shape is the documented async contract, verified in production
// 26/07/2026: `async` detaches the watcher so the turn can end, and `asyncRewake`
// is what turns its exit code 2 into a new turn. Without BOTH, the hook is just
// a process that blocks the end of a turn for nothing.
//
// No peer-id argument: settings.json is user scope, shared by every project, so
// a frozen peer-id there would point every session of every project at one
// inbox. wake-wait resolves its peer from ./.whisper-peer, like check-inbox.
//
// The platform timeout is set just above the watcher's own TTL so the watcher is
// the one that decides to stop: a process killed at the timeout never runs its
// cleanup, leaving a record behind that claims to be armed.
func installWakeHook(p store.Paths) string {
	return upsertHook(p, "Stop", "wake-wait", map[string]any{
		"async":       true,
		"asyncRewake": true,
		"timeout":     envInt("WHISPER_WAKE_TTL", 3600) + 30,
	})
}

// upsertHook installs one command hook (this binary + sub) under one event in
// ~/.claude/settings.json — user scope, so it covers every surface: CLI,
// VS Code, JetBrains, Desktop. extra carries the event-specific keys.
//
// Skipped when WHISPER_DIR is overridden (sandbox/tests) so we never touch the
// real settings there.
func upsertHook(p store.Paths, event, sub string, extra map[string]any) string {
	home, _ := os.UserHomeDir()
	if p.Root != filepath.Join(home, ".claude-whisper") {
		return "skipped (custom WHISPER_DIR)"
	}
	bin, err := os.Executable()
	if err != nil {
		return "skipped (cannot resolve binary path)"
	}
	cmdStr := bin + " " + sub
	settings := filepath.Join(home, ".claude", "settings.json")

	root := map[string]any{}
	if b, err := os.ReadFile(settings); err == nil {
		// NEVER clobber a settings.json we cannot parse: a stray trailing comma
		// or JSONC would otherwise be rewritten away, destroying the user's
		// model/env/permissions/other hooks. Abort instead.
		if strings.TrimSpace(string(b)) != "" {
			if err := json.Unmarshal(b, &root); err != nil {
				return "skipped (settings.json unparseable — fix it, then re-run)"
			}
		}
	}
	hooks, _ := root["hooks"].(map[string]any)
	if hooks == nil {
		hooks = map[string]any{}
	}
	entries, _ := hooks[event].([]any)

	// Idempotence is per SUBCOMMAND, not per command line: a binary reinstalled
	// under another path (go install, then a manual build elsewhere) used to be
	// appended as a SECOND hook, so both ran at every event — and the older path
	// is usually the dead one. Say which command owns the event instead, and let
	// the operator fix it knowingly.
	for _, entry := range entries {
		em, _ := entry.(map[string]any)
		hs, _ := em["hooks"].([]any)
		for _, h := range hs {
			hm, _ := h.(map[string]any)
			c, _ := hm["command"].(string)
			if c == cmdStr {
				return "already configured"
			}
			if hookRuns(c, sub) {
				return "already configured, from another binary: " + collapseHome(c) +
					" (remove that " + event + " hook if it is stale)"
			}
		}
	}
	h := map[string]any{"type": "command", "command": cmdStr}
	for k, v := range extra {
		h[k] = v
	}
	entries = append(entries, map[string]any{"matcher": "", "hooks": []any{h}})
	hooks[event] = entries
	root["hooks"] = hooks

	b, err := json.MarshalIndent(root, "", "  ")
	if err != nil {
		return "skipped (marshal error)"
	}
	if os.MkdirAll(filepath.Dir(settings), 0o755) != nil {
		return "skipped (mkdir)"
	}
	tmp := settings + ".tmp"
	if os.WriteFile(tmp, append(b, '\n'), 0o644) != nil {
		return "skipped (write)"
	}
	if os.Rename(tmp, settings) != nil {
		os.Remove(tmp)
		return "skipped (rename)"
	}
	return "installed"
}

// hookRuns reports whether a hook command line runs the whisper subcommand sub.
// Word-exact: a substring match would take "check-inbox" inside an unrelated
// path or argument for an installed hook.
func hookRuns(command, sub string) bool {
	for _, f := range strings.Fields(command) {
		if f == sub {
			return true
		}
	}
	return false
}

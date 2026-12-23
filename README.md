# claude-whisper

[![Tests](https://github.com/druide67/claude-whisper/actions/workflows/tests.yml/badge.svg)](https://github.com/druide67/claude-whisper/actions/workflows/tests.yml)
[![License](https://img.shields.io/badge/license-Apache%202.0-blue.svg)](LICENSE)
[![Go](https://img.shields.io/badge/Go-00ADD8?logo=go&logoColor=white)](#requirements)
[![macOS](https://img.shields.io/badge/macOS-000000?logo=apple&logoColor=white)](#requirements)
[![Linux](https://img.shields.io/badge/Linux-FCC624?logo=linux&logoColor=black)](#requirements)
[![zero daemon](https://img.shields.io/badge/zero%20daemon-purple)](#)

> Inter-instance communication that costs zero tokens and zero daemons. Works everywhere — CLI, VS Code, JetBrains, Desktop.

Your [Claude Code](https://claude.ai/code) instances can now talk to each other. One static binary — no server, no database, no runtime dependencies.

<p align="center">
  <img src="assets/demo.gif" alt="demo" width="600">
</p>

## The problem

Existing solutions for multi-instance communication only work in the CLI — switch to VS Code or JetBrains and you're out of luck. They also require daemons, databases, runtime dependencies, and burn tokens on polling.

## The solution

**claude-whisper** uses the filesystem as a message bus and Claude Code's native hooks as the event loop. Messages are JSON files. Delivery is atomic. Reception costs zero tokens when the inbox is empty.

**Works everywhere Claude Code runs** — CLI, VS Code, JetBrains, Desktop. No plugin compatibility issues, no CLI-only limitations. Hooks are defined at user level, active across all surfaces.

## Getting started

### 1. Install the binary (once per machine)

```bash
go install github.com/druide67/claude-whisper/cmd/whisper@latest
```

<details>
<summary>Or build from source</summary>

```bash
git clone https://github.com/druide67/claude-whisper.git
cd claude-whisper
go build -o ~/.local/bin/whisper ./cmd/whisper
```
</details>

### 2. Tell Claude to install

Open your project in Claude Code (CLI, VS Code, or JetBrains) and say:

> Install whisper for this project with peer-id "my-app". Run `whisper init my-app`.

Claude executes the command — it registers the peer and installs the hook. **That's it — one step per project.**

Repeat for each project with a unique peer-id (e.g. `backend`, `mobile`, `api`).

## Commands

| Command | Description |
|---------|-------------|
| `whisper init <peer-id>` | Register a project and install the hook |
| `whisper send <peer-id> "message"` | Send a message to a peer |
| `whisper send -t <thread> <peer-id> "message"` | Send with a thread tag (e.g. `auth-refactor`) |
| `whisper send -s <session-title> <peer-id> "message"` | Target ONE conversation of the peer (or `-s '*'` for all) |
| `whisper send -s '#4f3a1c02' <peer-id> "message"` | Target an untitled conversation by the start of its id — the label the hook renders for it |
| `whisper send -r <msg-id> <peer-id> "message"` | Reply to a message (tracks the reply chain, detects loops) |
| `whisper broadcast "message"` | Send to all registered peers |
| `whisper broadcast --until 3d "message"` | An announcement with an end date (`3d`, `12h`, `2026-12-31`): past it, it is archived unread |
| `whisper broadcast --replace -t <thread> "message"` | Retire your earlier announcements of that thread that nobody has read yet |
| `whisper peer <id> [retire\|restore\|pin\|unpin]` | Take a project out of service (its mail is refused), bring it back, or keep it from ever going dormant |
| `whisper list` | List peers with inbox status |
| `whisper clean [days]` | Remove archived messages older than N days (default: 7) |
| `whisper doctor` | Diagnose the whole bus: orphan inboxes, stale peers, unresolved warnings |
| `whisper rehome <wrong> <right>` | Move messages sent to a misspelled peer-id |
| `whisper wake [on\|off\|status\|reset]` | Autonomous wake-up: arm it, turn it off, see which sessions are watching, clear a locked-out one |

Messages are received automatically — the hook injects them into Claude's context at the next prompt. Empty inbox = silent, zero tokens.

### Projects you rarely open

A project without a prompt for 14 days (`WHISPER_DORMANT_DAYS`, `0` = never) is **dormant**. Broadcasts no longer pile up in its inbox: they are set aside, and its next prompt gets one short digest, minus the announcements whose end date has passed. Messages sent to it directly still wait in its inbox, untouched. It becomes active again by itself. `whisper list` shows who is dormant, pinned or retired.

## Message format

Messages support full markdown. Send rich, structured updates:

```bash
whisper send backend "## Auth refactor done

- New \`AuthProvider\` with OAuth2 support
- **Breaking**: \`getUser()\` now returns \`Promise<User | null>\`
- Run \`npm update @app/auth\` before merging"
```

The recipient sees:

```
━━━ 📨 whisper — 1 message(s) ━━━
> **frontend/Auth-work** (14:32) [msg-1712150400-a3f2]: ## Auth refactor done
>
> - New `AuthProvider` with OAuth2 support
> - **Breaking**: `getUser()` now returns `Promise<User | null>`
> - Run `npm update @app/auth` before merging
━━━
```

The line says which peer wrote it AND which of its conversations (`frontend/Auth-work`), plus the message id — that id is what `whisper send -r` replies to, so the answer goes straight back to the conversation that asked.

Thread tags appear in brackets:

```
━━━ 📨 whisper — 1 message(s) ━━━
> **frontend/Auth-work** (14:32) [auth-refactor] [msg-1712150400-a3f2]: Check your imports
━━━
```

## How it works

1. **Send** — `whisper send` writes a JSON file to `~/.claude-whisper/inbox/<peer>/`
2. **Receive** — a `UserPromptSubmit` hook (`whisper check-inbox`) checks the inbox at every prompt
3. **Empty inbox** — the hook exits silently in milliseconds — zero tokens, zero overhead
4. **Nobody typing?** — opt in and a `Stop` hook watches the inbox between turns, waking the conversation when mail arrives ([autonomous wake-up](#autonomous-wake-up--dont-wait-for-the-next-prompt))

```
💻 Instance A                        💻 Instance B
     │                                    │
     │  whisper send B "hello"            │
     └──── 📄 ──→ ~/.claude-whisper/ ─────┘
                    inbox/B/msg.json
                         │
              user types a prompt
                         │
                    📨 hook reads inbox
                    ✉️  message shown to Claude
```

### Reliability

Nothing fails silently. Anything that could lose or stall a message — an inbox nobody reads, a message that can't be archived, a runaway reply loop, a corrupt state file — writes a **sentinel** under `state/warnings/` and surfaces in `whisper doctor`. Sends to unregistered peers are refused (typos don't become black holes), duplicates within a short window are deduplicated, and every write is atomic.

## Advanced

### Multiple sessions on one project — target the right conversation

Running several Claude Code conversations in parallel on the same project? Rename each session in the UI (the pencil next to the session name) and its title becomes an **address**:

```bash
whisper send -s "SEO" website "the sitemap question is for you"
whisper send -s '*' website "FYI everyone: deploy at 5pm"
```

Only the session titled `SEO` sees the first message — the others aren't even shown it. `-s '*'` goes to every live session (archived once all have seen it). Without `-s`, the message goes to the project's **mailbox holder**: the conversation you designated with `whisper holder <title>` (or `whisper holder me` from inside it), otherwise the oldest one still open. A side conversation opened in the same folder never eats the main one's mail. A message in a thread (`-t`, inherited by replies) goes to the conversation that last wrote or read in that thread, and waits for it if its window is closed.

Every delivered line names the conversation that wrote it — `> **website/SEO**`, or `> **website/#4f3a1c02**` for a session that was never renamed — so two conversations of one peer can no longer be mistaken for each other. An untitled conversation also gets a short generated name such as `~cedre`, shown in its banners and accepted by `-s`; whisper remembers every name a conversation carried for 30 days, so an old name or a long-closed window stays reachable. **Both labels are addresses**: `-s SEO` reaches the titled one, `-s '#4f3a1c02'` reaches the untitled one by the start of its session id (`#` followed by 8+ characters of the id is reserved for that; it cannot be a title). Whatever a banner shows you, you can paste it into `-s`.

Delivery is exactly-once (atomic claim before rendering), and nothing is ever lost. A message aimed at a session nobody carries waits, shows up in `whisper doctor` and in the sender's terminal, and after 8 hours (`WHISPER_ROUTE_TIMEOUT`) is delivered in full to the next conversation of the peer, under a banner saying where it was aimed. (`WHISPER_ESCALATE_MODE=metadata` restores the older behaviour, where an explicitly addressed message was handed over as metadata only — measured over a month, every such hand-over was a mis-typed address and none a deliberate withholding, so full delivery became the default.) A reply that the tool addressed automatically falls back as soon as its addressee is proven gone. A conversation that is still running always keeps its own mail, however long it takes to come back.

A message is never delivered back to the conversation that wrote it, so two conversations of the same project can write to each other safely: if the sender is the only one open, the message waits for the next one. `send` accepts a conversation whose window is closed (the message waits for it), refuses your own conversation, and refuses an address nobody carries when it can prove that other conversations are running — the refusal lists what would reach, and `-F` sends anyway. When nothing can be proven (another machine, an isolated profile) it warns and sends. `whisper list --sessions` shows every addressable session, titled or not.

Every prompt that holds an addressed message back writes why into `state/delivery.log` (`held`, one line per message, session and reason); `whisper doctor` sums them up, and relabels as `vanished` a pending sentinel whose message has left the disk without a trace.

### Autonomous wake-up — don't wait for the next prompt

By default a message is delivered at the recipient's next prompt. If nobody is typing, it waits: measured on a real bus, half the messages waited over 30 minutes and one in ten over 13 hours.

`whisper init my-app --wake` installs a `Stop` hook (`whisper wake-wait`) that closes that gap. At the end of each turn it watches the inbox in the background; when mail lands, it exits with code **2**, and the platform starts a new turn — which delivers the message through the usual inbox hook. End to end: seconds instead of hours, with nobody at the keyboard.

This is Claude Code's own documented `async` + `asyncRewake` hook contract — **not** keystroke simulation, not a fake prompt, not a daemon. Nothing is typed anywhere, and no process survives the conversation it belongs to.

It is **opt-in**, and stays that way: the hook lives in user-scope settings, so arming it in one project arms it everywhere, and a mechanism that makes the model take a turn — spending quota, running tools — with nobody at the keyboard is asked for explicitly. A wake-up that arrives in five seconds does not only make the answer fast; it makes the mistake fast, before anyone can stop it.

What it deliberately refuses to do:

- **It never delivers anything itself.** It says "there is mail" and stops; the woken turn does the delivery. One message, one delivery.
- **It never guesses which conversation you meant.** If a message is addressed to the *project* rather than to one conversation, and several conversations of that project are running, no wake-up happens at all — the message waits for a human. Automating that coin toss is how a message reaches the wrong conversation, which has already caused contradictory orders on a production system. Address one conversation (`-s "title"`) and the wake-up is immediate.
- **It never speaks with your authority.** The wake-up banner carries no message content and states explicitly that nobody typed a prompt and that a peer — not you — is talking.
- **It never runs where nobody can be woken.** A single-shot run (`claude -p`, an SDK session, an MCP server) has no next turn: the watcher exits immediately instead of blocking the run or announcing a message to nobody.
- **It never runs unbounded.** Each conversation gets a budget of wake-ups per hour, and a session that burns through the daily allowance is locked out for 24 hours (`WHISPER_WAKE_TRIP_HOLD`, in seconds, never less than a day; `0` keeps it locked until you run `whisper wake reset`). The session is told at every prompt while the lock-out lasts.

```bash
whisper init my-app --wake   # opt in (user scope: every project on this machine)
whisper wake status          # armed? which sessions are watching, who is locked out
whisper wake off             # kill switch: stops every watcher now
whisper wake on
whisper wake reset --all     # clear the lock-outs now instead of waiting for the hold
```

The kill switch is a plain file, so it works even if the binary is the thing misbehaving: `touch ~/.claude-whisper/state/wake-off`. And because a wake mechanism that silently stops working looks exactly like a quiet bus, `whisper doctor` correlates the wake-ups requested with the deliveries that followed and raises a sentinel when the ratio hits zero.

### Cross-machine peers (SSH transport)

A peer on another machine — even a non-Claude agent — can join the bus. Register it with `whisper init <peer-id> --transport ssh-spool`, and lock an SSH key to the spool with a forced-command in `authorized_keys`:

```
restrict,command="/path/to/whisper spool-server <peer-id>" ssh-ed25519 AAAA…
```

The remote side polls with three whitelisted verbs (`fetch` / `deposit` / `confirm`) — the key can spool messages for that one peer and nothing else: no shell, no other commands, identity enforced (`from` is forced to the key's peer-id), recipients validated, payloads bounded, backlog capped.

## Comparison

| | claude-whisper | claude-peers-mcp | claude-ipc-mcp |
|---|---|---|---|
| **Daemon** | None | HTTP broker | TCP broker |
| **Database** | Filesystem | SQLite | SQLite |
| **Runtime** | single static binary | Bun | Python 3.12 |
| **Tokens at rest** | 0 | ~500-800/poll | ~50-200/poll |
| **Network surface** | none (opt-in SSH transport) | localhost:7899 | localhost:9876 |
| **Setup time** | < 1 min | 5-10 min | 10-15 min |
| **IDE support** | CLI, VS Code, JetBrains, Desktop | CLI only | CLI only |

*Competitor figures are approximate, based on public repositories.*

## Requirements

- **macOS** or **Linux** (WSL on Windows)
- **Go 1.22+** to build (none at runtime — the binary is static)
- **Claude Code** v2+ (CLI, VS Code, JetBrains, Desktop)

## Security

- **No network surface by default** — everything stays on the local filesystem. The optional SSH transport is the single network-facing entry point, locked down by an SSH forced-command (whitelisted verbs, never evaluated).
- **Unix permissions** — `~/.claude-whisper/` is `0700`, messages are `0600`
- **Atomic writes** — unique temp file + rename (no partial reads), cross-process mutations under `flock`
- **Input validation** — peer-ids restricted to `[a-zA-Z0-9-]`, path traversal blocked, single validation source
- **No secrets** — messages are plain text files, don't send credentials

## Limitations

- **Cowork**: can send messages but cannot receive automatically (sandbox limitation).
- **Not a chat**: delivery happens at a turn boundary — the recipient's next prompt, or the end of its current turn when autonomous wake is armed (see above). Never in the middle of a turn.

## Contributing

Issues and PRs welcome. Run `go test ./...` before submitting. See [CONTRIBUTING.md](CONTRIBUTING.md) for details.

If claude-whisper is useful to you, a star helps others discover it.

## License

Apache 2.0

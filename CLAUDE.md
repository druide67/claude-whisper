# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

# claude-whisper

## Identity
OSS project: Inter-instance IPC for Claude Code.
Philosophy: "The filesystem IS the message bus. Hooks ARE the event loop."

## Principles
- Zero daemon, zero tokens at rest, zero runtime dependencies (one static Go binary)
- Works on CLI, VS Code, JetBrains, Desktop (hooks in `~/.claude/settings.json` — user scope)
- Cowork: send only (sandbox limitation — hook can't access host filesystem)
- Fail-loud: anything that could lose or stall a message writes a sentinel under `state/warnings/` instead of failing silently
- Security by design: Unix permissions, no network surface by default; the optional SSH transport (`whisper spool-server`) is the single, opt-in network-facing entry point, locked down by an SSH forced-command

## Dev commands

```bash
go build ./...            # build everything
go vet ./...              # static checks
go test ./...             # full test suite
go test ./internal/cmd -run TestSend -v          # one test
go build -o ~/.local/bin/whisper ./cmd/whisper   # install locally

# CLI usage (one binary, git-style subcommands)
whisper init <peer-id> [project-dir] [--wake]   # autonomous wake is OPT-IN
whisper send [-t thread] [-f from] [-r reply-to] [-s title|'#idprefix'|'*'] [-p normal|urgent] [-F] <peer> "message"
                                  # -F also overrides the send gate (a -s nobody carries while live sessions are proven)
whisper broadcast [-t thread] [-f from] [-p normal|urgent] [-s '*'] [--until 3d] [--replace] "message"
                                  # exit 1 if ANY recipient was refused (partial send)
whisper list [--sessions]
whisper clean [days]
whisper doctor [--fix] [--yes] [--list-orphans]
whisper holder [--peer P] [<title>|'#idprefix'|me|--clear]   # who takes the peer's unaddressed mail
whisper rehome <wrong-peer> <correct-peer> [--yes]
whisper peer <id> [retire|restore|pin|unpin]   # out of service / back / never dormant
whisper wake [on|off|status|reset [<session-id>|--all]]   # kill switch, who is watching, clear a lock-out
```

## Architecture

### Communication flow

```
Instance A (sender)          Filesystem                    Instance B (receiver)
       |                    ~/.claude-whisper/                      |
       |-- whisper send B "hello" -->                               |
       |    writes inbox/B/msg-<ts>.json                            |
       |                                                            |
       |                         <--[user types a prompt]-----------|
       |                    hook `whisper check-inbox` runs         |
       |                    injects messages via plain stdout       |
       |                                          [LLM sees msgs]-->|
```

The `UserPromptSubmit` hook is the event loop — runs at every prompt, 0 tokens when the inbox is empty.

### One binary, four entry points

`cmd/whisper/main.go` dispatches to one function per subcommand:
- **CLI**: `whisper send|broadcast|list|clean|init|rehome|doctor|wake`
- **Hook**: `whisper check-inbox` — reads the Claude Code event JSON on stdin, renders pending messages on stdout (plain text, exit 0), archives what it delivered. Consuming (archiving) is gated by an event ALLOWLIST of exactly ONE event — `UserPromptSubmit`. Every other event (`SessionStart`, `Stop`, resumes, unknown/future ones) renders **UNADDRESSED mail** without consuming, so a message is never archived toward a surface that can't display it. Measured consequence (before session addressing existed): `SessionStart` accounted for 52 of 231 journal lines and 12 % of messages were rendered there before being consumed at the next prompt — a deliberate double render, re-delivery over loss.
  - **A message carrying an address is NOT rendered at all** on a non-consuming event: claiming is what makes exactly-once delivery possible, and a claim on an event that cannot consume would hand the mail to a surface that may never archive it. So an addressed message waits for the next `UserPromptSubmit` of the session it names. Since `send` now fills `session_id` on every reply, this is the common case, not the exception — a peer answering you will not appear at `SessionStart`.
  - **Why not `Stop`** (evaluated and rejected, despite the appeal of delivering a message that arrives mid-turn at the END of that turn): plain stdout is added to the context for exactly three events — `SessionStart`, `UserPromptSubmit`, `UserPromptExpansion`. For every other event it goes to the debug log and nowhere else (documented, and verified in the shipped binary, which drops the `hook_success` attachment for any other `hookEvent`). The `Stop` channels that DO reach the model (`additionalContext`, or stderr with exit 2) both keep the turn going, i.e. they re-wake the model — that is `whisper wake-wait`'s job, and it never consumes on purpose. Since the woken turn fires `UserPromptSubmit` (measured), the gain is already there via the one event proven to inject; consuming in `check-inbox` too would race two `Stop` hooks over one file. On `Stop`, exit 2 means "don't stop", so every path here keeps exiting 0.
  - `SessionStart` could consume by that rule and stays render-only anyway: a submitted prompt proves someone is reading, a started session does not (`claude -p`, an editor restoring tabs).
- **Wake hook**: `whisper wake-wait [peer-id]` — the `Stop` hook, `async: true, asyncRewake: true`. Blocks until mail lands, then exits **2**, which is what makes the platform start a new turn ("runs in the background and wakes Claude on exit code 2. The hook's stderr […] is shown to Claude as a system reminder"). See *Autonomous wake* below.
- **SSH transport**: `whisper spool-server <peer-id>` — forced-command target for remote peers. Spool-only: verbs `fetch`/`deposit`/`confirm` from `$SSH_ORIGINAL_COMMAND` are whitelisted and never evaluated; the peer-id is the trust anchor frozen in `authorized_keys`; `deposit` forces `from == peer-id`, validates the recipient against `peers.json` (fail-closed if absent), bounds stdin, rejects anything `check-inbox` couldn't later parse, never overwrites, and caps the per-recipient backlog.

### Internal packages

- `internal/peerid` — THE validation regexes (peer-id, session-id, msg-id). Single source; never inline a copy.
- `internal/msg` — `Message` type + stable JSON (de)serialization. Defaults applied on parse (`priority:"normal"`, `ttl:3600`).
- `internal/store` — paths, `AtomicWrite` (unique tmp + rename), `Lock` (flock), `UpdatePeers` (locked read-modify-write), config. All cross-process mutation goes through this package. `peers.json` entries are `map[string]any` so unknown/future fields survive upserts.
- `internal/warn` — THE atomic sentinel writer/clearer (`state/warnings/<kind>-<key>.warn`). Single source.
- `internal/multi` — multi-session state (see below).
- `internal/cmd` — one function per subcommand, each returning an exit code.

### Session routing (multi-session)

Several Claude Code conversations can share one project/peer; a message can target ONE of them, by session id (`session_id`, filled automatically on a reply — see `send`) or by user-set session title (`session`, the rename pencil in the UI): `whisper send -s "Some-Title" <peer> …`. Rules, in order of trust:

- **The message's own address alone decides its fate.** A session that cannot prove its identity (no/invalid `session_id`, unreadable state) never consumes a targeted message — mis-delivery is structurally impossible, worst case is a loud wait.
- **The id wins over the title** (`msg.Target()`): an id cannot collide, cannot be renamed, and every session has one, while a title is optional — measured: the peers accumulating the most waiting time ran title-less sessions, structurally unaddressable before id routing. A message carrying BOTH a title that matches and an id that does not is REFUSED: the weaker field never rescues a delivery the stronger one denies. No re-identification applies to an id (nothing to rename).
- **The recipient decides which inbox, not the directory.** `to != peer` is checked before anything is rendered: `run/claims/` and `run/processing/` are global, so a foreign message can physically sit in the wrong inbox. It is moved to the right one with a `misfiled` sentinel (kept after the move: the delivery is repaired, the defect that misplaced it is not). A message whose `to` is unusable, or that cannot be parsed, stays exactly where it is behind an `undeliverable` sentinel — dropping it loses mail, rendering it is mis-delivery.
- Identity = the hook event's `session_title` (undocumented field; absent = anonymous), **confirmed against the last `custom-title` record in the transcript tail before any claim** — the event value can lag one beat behind a UI rename.
- **Exactly-once via owned claims**: delivery renames the file into `run/claims/<session-id>/` before anything is emitted. Claims of dead sessions (heartbeat past `WHISPER_SESSION_GRACE`, default 36h) are re-inboxed — into the inbox of the peer each message is ADDRESSED to, never the running peer's. One claims tree serves every peer while each registry knows only its own sessions, so the reclaim of "unknown" sids is bounded to messages addressed to the running peer: re-inboxing a foreign LIVE claim races its archive, and that race delivers the message twice. A session re-delivers its own leftovers on its next run (re-delivery over loss, always).
- `-s '*'` broadcasts: every live session renders it, archived once every session that can STILL render it has seen it (seen-sets in `state/multi/<peer>.json`, mutated under flock). "Still" = a live process where the registry proves it covers this surface, heartbeat otherwise: waiting on the seen-mark of a window closed five minutes ago kept a broadcast pending for the whole 36h grace, and doctor's watcher check read that stale pending as a `wake-disarmed` peer.
- No `-s` = consume-once by the peer's **mailbox holder** (`peerHolder`), not by whichever session prompts first. With a registry that proves which sessions run, exactly one session takes unaddressed mail and re-routes past the timeout: the designated one (`whisper holder`, stored as `holder_title`/`holder_sid` in `state/multi/<peer>.json`) when it runs, else the oldest running session (`first_seen`), never the message's author. Others hold it as `not-holder`; the wake watcher wakes only the holder. A session that starts while another one holds the mailbox previews nothing: it prints one line naming the holder and `whisper holder me`, the gesture that moves the mail there (`waitingNotice`) — a preview of mail a sibling would take read as delivered, then lost. Measured: a side session opened in a peer's folder read five messages meant for the main one, and a reply to a closed window's thread landed in an unrelated sibling. When the registry cannot prove who runs, the first consuming session takes it, as before.
- **A known thread is an address** (`threadOwner`, `routeByThread`). Each peer's registry records, per thread, the session that last SENT (`send`) or READ (`check-inbox`) in it (`threads` in `state/multi/<peer>.json`, dropped with the session at GC). Unaddressed mail of that thread goes to that session, not to the holder: running elsewhere = held `thread-owner-elsewhere`; closed = held `thread-owner-closed` until `WHISPER_ROUTE_TIMEOUT`, then the holder takes it under a `re-routed` banner naming the thread. A carrier the registry no longer knows, or the message's own author, is ignored. A `-r` reply inherits its parent's thread. The watcher wakes the carrier, not the holder.
- **Every rendered line says WHICH conversation speaks**: `> **peer/Title**`, or `> **peer/#12345678**` (short session id) when the sender is untitled, from `from_session`/`from_session_id` — re-validated at render time, since those fields can arrive from the network. `state/delivery.log` records the same under a `senders` key, so a post-mortem can tell two sessions of one peer apart (measured: two of them issued contradictory production orders 20 min apart, and both rendered as the same `> **peer**` line).
- **Liveness is asked before age; WHO chose the address decides the fate.** A target the registry PROVES is running — by id, and equally by title — keeps its mail however long the wait: age says nothing about where a message belongs, and re-routing a running conversation's reply to a sibling is mis-delivery with the widest blast radius (the whole content). Proof of death is POSITIVE and never mere absence: the peer's own registry has an entry for the target (so a live process would necessarily show up) AND no process holds it. A session the registry never recorded is UNKNOWN, not dead — multi state lost or reset, GC at 36h on a window that has not prompted since, a transport deposit naming a session id this host has never seen — and an unknown target keeps the timeout as its judge. A target PROVEN gone ends the wait at once, no timeout: an address the TOOL chose (a reply's automatic `session_id`, no `session`) falls back to peer level and is delivered IN FULL behind a `re-routed` banner — before that address existed the same reply reached the next prompt, and a default nobody asked for must not turn an immediate delivery into archived content nobody reads. An address the OPERATOR chose (`-s`, so the message carries `session`) keeps its wait and, past `WHISPER_ROUTE_TIMEOUT` (default 8h), is handed to the next consuming session as *metadata only* (from/target/archive path — never the content) with an `unrouted` sentinel: withholding the content until a reader opts in is the whole point of a deliberate address. When the registry can prove nothing, the timeout remains the only thing that ends a wait. The convention "`session_id` alone = automatic" IS part of the disk contract: a future flag addressing a session BY ID must mark itself explicitly, or it would silently inherit the fallback. `'*'` never escalates before the grace.
- **`unrouted-pending`** appears as soon as no session ABLE TO CONSUME carries the target (heartbeat inside grace AND a live process, `runningSessions`), and it names which of the two fates awaits (`on_timeout`). The heartbeat alone (36h) meant the most frequent wait — window closed this morning, heartbeat fresh — raised nothing at all: 5 of 14 peers carried such a session, one closed 28h earlier.
- Title grammar (enforced at `send` AND `spool deposit` — the field arrives from the network): NFC-normalized, trimmed, ≤ 64 runes, no control characters, `*` reserved — and **`#` + 8..64 id characters reserved too** (`peerid.IsPrefix`): that value in `session` addresses the session whose id STARTS with it (`routeByPrefix`). It is exactly the label `senderLabel` renders for an untitled sender, so what a banner shows is what `-s` accepts — before that, 22 of 22 messages that copied the label matched nobody while their target existed. A session actually titled `#abcd1234` is unreachable by title (documented, not worked around). Still explicit (a `session` value), so it keeps the operator regime without a new field.
- **Fate past the route timeout (`WHISPER_ESCALATE_MODE`, default `full`).** An explicit address whose target is not PROVEN live is, past `WHISPER_ROUTE_TIMEOUT`, delivered in full to the next consuming session under a `re-routed` banner naming the intended target — the same fate the automatic address always had. `metadata` restores the metadata-only escalation (`undelivered` banner, `(escalated)` in the journal). Measured: 27 metadata-only escalations, 0 deliberate withholdings, every one a mis-typed address by an LLM sender. A proven-live target keeps its mail in both modes; no acceleration on "unknown" — a registry entry GC'd at 36 h is not proof of death.
- **A message is never delivered to the session that wrote it** (`ownMessage`: same peer, `from_session_id` == this session): not peer-level, not re-routed, not as a broadcast (which counts as seen by its author and is archived only once another session has read it), and the wake watcher never wakes its author for it. Held as `own-message`. Measured: a session alone on its peer sent to a closed sibling, was refused, retried peer-level and read its own message at the next prompt.
- **The send gate** (`gateSessionTarget`), evaluated WITHOUT the sender's own session: a target carried by another running session passes; one carried only by a closed window (still in the registry) passes with a warning naming its fate; the sender's own title or `#` prefix is REFUSED; an unknown target is REFUSED when the registry proves other running sessions, with the list of addressable ones and a `-F` hint for a window closed longer than the registry remembers. Without proof: warning, and the message goes. `-F` overrides. The advisory it replaced was on stderr, which an LLM sender never reads: 7 of the 27 lost contents had carried it.
- **Holds are journaled** (`held` key in `state/delivery.log`, one entry per message × session × reason, memory in `run/held/<sid>.json` pruned to what is still pending). Reasons: `target-{id,title,prefix}-live-elsewhere`, `target-{id,title,prefix}-unknown`, `identity-unproven`, `own-message`, `not-holder`, `thread-owner-elsewhere`, `thread-owner-closed`; `own_title_event` is added when the event's title disagreed with the transcript. Consuming runs with an identity only. Before this, three prompts holding two addressed messages left no line at all.
- **A hook serves the project's peer, not the shell's folder** (`hookProject`): `check-inbox` and `wake-wait` read `.whisper-peer` in `CLAUDE_PROJECT_DIR`, the folder Claude Code was started in. A hook's cwd follows every `cd` (measured): a turn ending in a folder without a peer armed no watcher and said nothing (98 of 904 turns in a week), and one ending in another peer's folder read that peer's mail. A prompt also removes the session from every other peer's registry (`evictElsewhere`), where a stray entry would hold a mailbox it never reads. A session no registry knows may sign with the directory's peer, but its message carries no `from_session_id`, and it is told that replies go to that peer's sessions.
- **The sender is the session's peer, not the directory's** (`selfPeer`). Without `-f`, `send` and `broadcast` sign with the peer whose registry recorded this session's heartbeat; `./.whisper-peer` only decides outside a session or for a session no registry knows. Measured: a session whose shell had `cd`'d into another peer's project sent three messages signed with that peer's name, to that very peer. The override is announced on stdout; `-f` still wins.
- Renames re-identify: a message sent to your OLD title before you renamed still finds you (bounded by the rename observation instant).
- **Generated names and the name memory** (`internal/multi/names.go`). Every session gets a stable generated name `~word` at its first heartbeat (`auto`), unique within its peer: it is the address of an untitled session, an alias of a titled one, and what `send` stamps as `from_session` for an untitled sender — so the banner shows a name a reader can answer. `names` in `state/multi/<peer>.json` remembers every title and generated name a session carried → its last carrier, for `WHISPER_NAME_RETENTION_DAYS` (30) — well past the 36 h session GC. A message to a name goes to its last carrier while no running session carries it (any rename ago); the send gate treats a remembered name as a closed window, never as a typo; `list --sessions` shows remembered names.

### Dormant, pinned and retired peers (`internal/cmd/dormant.go`)

Measured on rarely opened projects: over half of the waiting mail was expired announcements, a third was general rules, a tenth was really for them.

- **Dormant is derived, never stored**: a local peer whose last prompt (newest session heartbeat, else `last_seen`, which an editor also refreshes) is older than `WHISPER_DORMANT_DAYS` (14, `0` = off), neither `pinned` nor `retired`. No known date, or a transport peer: never dormant.
- **Only `broadcast` changes**: its copy goes to `dormant/<peer>/`. A direct `send` still lands in the inbox and says the peer is dormant.
- **One digest** (`takeDigest`), at the first consuming prompt of the session that takes the peer's unaddressed mail: 20 lines at most, the rest counted, a cut line says so, everything moved to `archive/` with a fresh mtime (retention starts at the digest) and journaled under `digest`.
- **`expires`** (`broadcast --until`) is honoured everywhere: archived unread, counted in one line, journaled under `expired`, never woken for. An unreadable date never expires. `ttl` stays inert.
- **Remote peers** are never dormant: `spool-server fetch` archives expired announcements itself and stamps `last_seen` (one write per five minutes at most), the only sign of life a remote peer gives.
- **`--replace`** archives the sender's earlier pending copies of the same thread, recognised by the `broadcast` mark: a direct message can never match. It holds the recipient's state lock and counts only the files it moved itself. Journaled under `replaced`.
- **`retired`** refuses `send` (even with `-F`), spool deposits and rehoming; mail already in the inbox stays deliverable, and a session opened there is told at its first prompt. An unreadable flag file lets mail through, with a warning to the sender and a `peer-flags` sentinel.

### Autonomous wake (the `Stop` hook)

Passive delivery waits for a human prompt: measured: p50 33 min and p90 13.6 h. `whisper wake-wait` closes that gap by using the documented `asyncRewake` contract — a `Stop` hook that exits 2 starts a new turn — proven end-to-end the same day (3.1 s from file creation to the model speaking, no keystroke). Rules, all learned that day:

- **The watcher never delivers.** It exits 2 and stops there; the woken turn fires `UserPromptSubmit` (measured), so `check-inbox` does the claiming/rendering/archiving exactly as usual. Delivering from both places is how one instruction gets executed twice.
- **Its stderr is untrusted data, and carries no content.** The injected payload arrives with the `user` role, so it would otherwise borrow the human's authority; the banner says out loud that nobody typed a prompt and that this is a peer talking.
- **Opt-in, never inherited.** `whisper init <peer> --wake` installs the hook; plain `init` does not. `~/.claude/settings.json` is user scope, so arming it while initialising one project would arm it for every session of every project, `claude -p` cron jobs included — and the mechanism makes the model take a turn, spend quota and run tools with nobody at the keyboard.
- **It refuses surfaces that cannot be woken.** `CLAUDE_CODE_ENTRYPOINT` decides, against an ALLOWLIST of attended surfaces (`cli`, `claude-vscode`, `claude-desktop`, `remote*`…; `WHISPER_WAKE_SURFACES` adds more). `claude -p` sets `sdk-cli` (measured on 2.1.211/2.1.219, with and without SDK variables inherited): there is no next turn there, and the platform only backgrounds an `asyncRewake` hook for an interactive or streaming session — a hook declared with `asyncRewake` alone (a hand-written or third-party one) would BLOCK such a run until the watcher's TTL. Unknown entrypoint → no wake plus a `wake-unknown-surface` sentinel: losing autonomous wake degrades to passive delivery, arming on a headless run stalls it.
- **It refuses ambiguous targets.** A message with no session field used to go to whichever session prompts first — a lottery that mis-delivered 33 % of the verifiable deliveries. When the registry proves which sessions run, it has one owner (the mailbox holder) and only that session is woken. Otherwise, with ≥ 2 sessions of the peer *running*, no wake happens at all: a `wake-ambiguous-<peer>` sentinel is written and passive delivery decides. One running session cannot be mis-addressed, so it wakes normally. "Running" is only ever counted from PROCESSES: the native session registry (`<config>/sessions/<pid>.json`) when it proves it covers this surface by knowing our own sid, otherwise our own live watcher locks. Never from heartbeats — `WHISPER_SESSION_GRACE` is 36 h, so counting those made any peer that had seen two conversations since yesterday look permanently crowded and killed the mechanism for it, behind a sentinel that claimed the opposite.
- **A budget, and a brake that holds for a day.** The ambiguity refusal only covers peer-level mail; a session-addressed message wakes unconditionally, and since `send` auto-addresses every reply the reply path had no brake at all (the pair circuit breaker throttles — measured ~1 message/30 s indefinitely — it never locks). So: `WHISPER_WAKE_BUDGET` wake-ups per session per hour (sliding, reopens), and `WHISPER_WAKE_TRIP` per 24 h writes `run/wake/<sid>.tripped` and locks that session out for `WHISPER_WAKE_TRIP_HOLD` (24 h, never less: the daily count is still full before that; `0` = until a human runs `whisper wake reset` or `rm`s the file). A runaway stays stopped overnight; a merely busy day used to cost weeks of silent lock-out (measured: weeks, on a busy day with no loop). A wake-up that arrives in 5 s makes the *mistake* arrive in 5 s too.
- **One watcher per session, each message announced at most `WHISPER_WAKE_RETRY` times.** Every turn ends with a new `Stop`, so: a non-blocking flock on `run/wake/<sid>.lock` (a second watcher must EXIT, not queue — and the arming retries briefly, because the liveness probe used by `doctor`/`wake status` takes that same lock for a few microseconds). A message already delivered after its wake is never announced again; one that woke *nobody* is retried up to the limit, because permanently spending a message's only announcement on a wake into the void means that conversation is never told about it again.
- **Bounded life**: dies with the Claude Code process owning its session (resolved through the same registry — *not* `os.Getppid()`, which is the intermediate shell), and at `WHISPER_WAKE_TTL` whatever happens. When the registry cannot identify us at all, the leash drops to `WHISPER_WAKE_BLIND_TTL` (5 min) with a periodic re-probe and a `wake-no-owner` sentinel — "no guard for a full hour" is how a watcher outlives its window. The `Stop` hook's own `timeout` is set just above the TTL so the watcher is the one that decides to stop and can clean up its record.
- **Kill switch**: `state/wake-off`, tested first thing by every watcher, before any other state. `whisper wake off` writes it and signals live watchers; `touch`/`rm` on that path is the documented equivalent when the binary itself is suspect.
- **Arrival detection**: kqueue on the inbox directory on darwin (a message arrives as a rename, reported as `NOTE_WRITE`), plain polling elsewhere — a hint either way, the caller always re-scans. The loop still comes round every `WHISPER_WAKE_POLL_MS` because the kill switch and a dead owner are not filesystem events.
- **Requested vs effective**: `state/wake.log` (one line per wake-up requested) correlated with `state/delivery.log` (what `check-inbox` did) is the only way to tell a broken mechanism from a quiet bus — `doctor` reports the ratio and writes `wake-ineffective` when it is zero.

### Message format

`inbox/<peer-id>/msg-<timestamp>-<rand>.json`:
```json
{
  "id": "msg-1712150400-a3f2",
  "from": "frontend",
  "to": "backend",
  "timestamp": "2026-04-03T14:00:00Z",
  "content": "...",
  "priority": "normal",
  "ttl": 3600,
  "hop_count": 0,
  "thread": "auth-refactor"
}
```

`thread` (via `-t`) and `in_reply_to` (via `-r`) are optional. `hop_count` follows the explicit reply chain and powers loop detection (soft warning past `WHISPER_HOP_MAX`, hard drop + sentinel past `WHISPER_HOP_HARD`).

Four more optional fields carry the addressing (all absent in the historical format, which stays byte-identical): `session`/`session_id` say WHICH session of the recipient must read it (see Session routing), `from_session_id`/`from_session` say which session wrote it — filled by `send` on every message, no flag involved, so a reply can find the conversation that asked.

Announcements carry `broadcast: true` and, with `--until`, `expires` (RFC 3339), honoured on announcements only.

Another, `returned_by[]`, is RESERVED and inert: the `whisper return` verb that wrote it was withdrawn (it resurrected an already-delivered message from the global archive on an id alone, so the session that had acted on it could get it a second time). Delivery ignores the field and `spool deposit` refuses a message carrying one — a list of session ids that suppresses a delivery is a field only a reader may ever write, and no reader writes it any more.

### The filesystem contract

The on-disk layout is a public interface — external tools (menu-bar apps, editor extensions) read it directly. Treat any change to these as a breaking change:
- **`run/` is ephemeral and machine-local, `state/` is persistent and synchronizable** — the split external readers rely on (the VS Code extension writes `run/.stignore` so Syncthing skips it). Anything naming a pid, a flock or a live process belongs under `run/`: replicating one host's locks onto another makes them look unheld there, and the resulting "cleanup" travels back and lets a second watcher arm beside a live one. The wake runtime moved from `state/wake/` to `run/wake/` for exactly that; readers still scan the old location so a watcher armed by an older binary stays visible and killable, and nothing is ever written there again
- `~/.claude-whisper/peers.json` — registry (`registered`, `last_seen`, `cwd`, optional `transport`)
- `state/peer-flags.json` — `{peer: {retired, pinned}}`, set by `whisper peer`; kept out of `peers.json`, whose entries an editor extension rewrites whole. A `retired: true` set by hand there is still honoured
- `inbox/<peer>/msg-*.json`, `archive/`, `dormant/<peer>/msg-*.json` (announcements set aside for a dormant peer)
- `state/config.json` — `{autoGlobal, modePerPeer}` (delivery modes for UI integrations)
- `state/recent-sends.json` — anti-duplicate ledger
- `state/pair-ledger.json` — sliding-window ledger of the anti-loop pair circuit breaker
- `state/wake-off` — kill switch of autonomous wake: exists = disarmed (content is informational only, never parsed)
- `run/wake/<session-id>.json` — watcher record `{pid, sid, peer, started}`, plus its `<session-id>.lock`. A record is an INTENT, not a proof: a watcher killed by `wake off` or by the hook timeout never cleans up, so a reader must check both the pid and the lock (flock dies with its holder) — `whisper wake status` and `doctor` do, WITHOUT creating the lock file if it is absent (no file = no watcher). A lock is swept by `wake off` and `doctor --fix` only when the FLOCK proves nobody holds it; age (twice `WHISPER_WAKE_TTL`) is a prefilter that can only make the sweep more conservative, since `TryLock` opens the file without writing and its mtime stays that of the first arming. Nothing else reaps them, and this directory is re-read at the end of every turn
- `run/wake/<session-id>.tripped` — hard wake lock-out `{session, peer, wakes_24h, limit, reason, clear}`. Present = this session gets no autonomous wake, whatever the limits say, until its mtime is older than `WHISPER_WAKE_TRIP_HOLD` or a human removes it (`whisper wake reset`, or `rm`)
- `state/wake.log` — append-only JSONL, one line per wake-up REQUESTED (`{ts, sid, peer, msg_id}`)
- `state/delivery.log` — append-only JSONL, one line per `check-inbox` run that rendered, consumed OR held something (`{ts, ev, sid, title, peer, consume, rendered, consumed[], rendered_ids[], senders{}, held[]}` — `senders` maps a msg-id to the SENDER's `{sid, title}`; `held[]` lists `{id, from, target, reason}` for addressed messages this run left alone, absent when none). `consumed[]` suffixes: none = delivered, `(peer-level)` = re-routed in full, `(escalated)` = metadata only, `(seen)` = broadcast. Correlating the two logs is what makes a dead wake path visible
- `run/held/<session-id>.json` — dedup memory of journaled holds (`"msg-id|reason": epoch`), ephemeral, pruned on every consuming run to messages still in the inbox
- `state/warnings/*.warn` — fail-loud sentinels. New kinds appear over time (`doctor` enumerates the directory rather than a list), and a given kind only emits the keys that apply: an `unrouted` for an id target carries `target_session_id`, one for a title target carries `target_session`. A reader must tolerate absent keys. `vanished-<msg-id>` is written by `doctor` when an `unrouted-pending` sentinel outlives its message — no inbox, no claim, no archive, no journal line — and is NEVER cleared by the tool: it is evidence for a human (observed once, unexplained).
- `.whisper-peer` — peer-id file in each project root (gitignored)

### Hook output

Plain text on stdout (exit code 0). This is the documented injection path for `UserPromptSubmit`/`SessionStart`; JSON `hookSpecificOutput` also works nowadays but brings nothing for pure context injection — stick to plain stdout.

## Conventions
- Atomic writes everywhere: unique tmp file + `rename` (see `store.AtomicWrite`)
- Cross-process read-modify-write only under `store.Lock` (flock on `<target>.lock`)
- `~/.claude-whisper/` is `0700`, files are `0600`
- Validation only via `internal/peerid` (peer-id: `^[a-zA-Z0-9][a-zA-Z0-9-]*$`)
- Sentinels only via `internal/warn`; a resolved condition must clear its sentinel
- Hook stays fast: no network calls, no subprocess spawning in `check-inbox`
- Tunables are env vars with safe defaults (`WHISPER_DIR`, `WHISPER_DUP_WINDOW`, `WHISPER_INLINE_MAX`, `WHISPER_OUTPUT_MAX`, `WHISPER_HOP_MAX`, `WHISPER_HOP_HARD`, `WHISPER_SESSION_GRACE`, `WHISPER_ROUTE_TIMEOUT`, `WHISPER_PAIR_SOFT`, `WHISPER_PAIR_HARD`, `WHISPER_PAIR_WINDOW`, `WHISPER_MAX_CONTENT_BYTES`, `WHISPER_MAX_PAYLOAD_BYTES`, `WHISPER_SPOOL_MAX_PENDING`, `WHISPER_STALE_DAYS`, `WHISPER_DORMANT_DAYS`, `WHISPER_WAKE_TTL`, `WHISPER_WAKE_POLL_MS`, `WHISPER_WAKE_LAG`, `WHISPER_ESCALATE_MODE` = `full`|`metadata`); a non-numeric or unknown value clamps to the default and never disables a safety mechanism
  - wake tunables: `WHISPER_WAKE_TTL` (3600 s — how long a watcher lives; `init` writes the `Stop` hook `timeout` just above it), `WHISPER_WAKE_BLIND_TTL` (300 s — the leash when the session registry cannot identify us), `WHISPER_WAKE_POLL_MS` (500 ms — the safety tick: kill switch + owner liveness, and the poll interval on non-darwin), `WHISPER_WAKE_LAG` (60 s — the window in which a delivery must follow a wake-up, for `doctor` and for the announcement memory), `WHISPER_WAKE_BUDGET` (12 wake-ups per session per hour), `WHISPER_WAKE_TRIP` (48 per 24 h → hard lock-out), `WHISPER_WAKE_TRIP_HOLD` (86400 s — how long that lock-out lasts; lower values are raised to it, `0` = until a human clears it), `WHISPER_WAKE_RETRY` (2 — announcements of one message to one session when no delivery follows), `WHISPER_WAKE_SURFACES` (extra `CLAUDE_CODE_ENTRYPOINT` values to treat as attended)

## Known technical constraints
- **Plugin hooks unreliable (#12151)**: plugin hooks execute, but their stdout/`additionalContext` is not reliably injected into context → define hooks in `~/.claude/settings.json` (user scope). (#10225 — plugin hooks not executing at all — was fixed upstream.)
- **Hook output**: plain stdout is the documented injection path for `UserPromptSubmit`/`SessionStart` (capped at 10,000 chars — keep `WHISPER_OUTPUT_MAX` below that). JSON `hookSpecificOutput` works nowadays, but adds nothing here — keep plain stdout.
- **Hook format in settings.json**: `{"matcher": "", "hooks": [{"type": "command", "command": "..."}]}`
- **Hook latency**: keep `whisper check-inbox` fast (< 200 ms; empty inbox is ~ms)

## Structure
- `cmd/whisper/` — main dispatch
- `internal/` — packages above, tests alongside as `*_test.go`

## Working rules
- On complex problems: PROPOSE a solution and WAIT for approval before implementing
- On simple fixes (typos, obvious bugs): fix directly

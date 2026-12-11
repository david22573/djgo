# GoDJ Improvement Plan (djgo + djui)

- Repo A - djgo daemon, CLI, Telegram bot: ~/djgo
- Repo B — `djui` web dashboard: `~/djui`
- Detailed, delegation-ready workstream cards:
  - `.planning/2026-11-26-djgo-djui-audit/workstreams-djgo.md` (W-D1..W-D7)
  - `.planning/2026-11-26-djgo-djui-audit/workstreams-djui.md` (W-U1..W-U9)

## Diagnosis

Highest risk is queue/state integrity. djui bypasses djgo's single-writer daemon and mutates mpv directly with array-index identity, while djgo itself has snapshot tmp-file races, stop/start lifecycle races, and swallowed IPC errors that corrupt recovery state. Several existing tests encode defective behavior, and one djgo test mutates live playback. Order: test safety first, then state integrity, then semantics/UX, then unification.

## Workstream index

| Card | Priority | Effort | One-liner |
|------|----------|--------|-----------|
| W-D1 | P0 | M | Safe test harness: fake controller, `mpvView` seam, `DJGO_LIVE` gating, meta-test proving suite cannot reach prod sockets |
| W-D2 | P0 | M | Snapshot/autosave integrity: unique tmp + fsync, error propagation, never persist zeros on failed reads, last-known-good retention |
| W-D3 | P0 | M | mpv generation/ownership so a stale `stop` cannot unlink a live socket; `pos` verifies the jump or fails explicitly |
| W-D4 | P0 | L | Restore correctness: ban-filter position remap, explicit pause both ways, target-entry wait, reject fully-banned restore |
| W-D5 | P1 | M | Ban enforcement: raw-URL title bypass closed (fail closed when unverifiable), persistence errors surfaced, position-aware purge |
| W-D6 | P1 | M | Bot ordering/safety: per-chat mutation lanes, offset persisted after handlers, confirm-then-act for Stop/Restore |
| W-D7 | P1 | S | `now`/`list` honesty: OK flags, real IDLE, `--:--`/`UNKNOWN` instead of zeros |
| W-U1 | P0 | L | Route djui through djgo's djd control socket (single writer; includes verified djgo verb-gap table) |
| W-U2 | P0 | L | Server mutation lane + stable mpv playlist entry IDs + idempotency keys |
| W-U3 | P0 | M | skip/prev verify movement; honest end-of-queue result |
| W-U4 | P0 | M | State honesty: playing/paused/idle/unavailable, nullable fields |
| W-U5 | P1 | M | Resolver: preserve non-YouTube URLs, `--no-playlist`, bounded fan-out |
| W-U6 | P1 | L | Cache/backfill convergence, honest counters, LRU/storage cap |
| W-U7 | P1 | M | History keyed on pos+entryID+title; save overwrite protection + fsync |
| W-U8 | P1 | L | Frontend reliability/a11y (includes new verified bug: pollCache calls showAuth every 5s, wiping the token field mid-typing) |
| W-U9 | P2 | S | Security: HTTP ReadTimeout, security headers, token perms tightened on read, no token in logs |

Each card in the workstream files carries Priority, Goal, exact Files + functions, ordered Approach, named regression tests with safe run commands, Acceptance checkboxes, a Delegation brief (reserved identifiers, forbidden actions, landmines), and Effort.

## Execution waves

Constraints: the `daemon` struct literal (`daemon.go:23-30`) is the highest-collision spot in djgo — one daemon.go agent per wave. `api.go` is the djui serial lane. Max 2 concurrent delegate agents. Every wave ends with its gate green before the next starts.

| Wave | djgo lane | djui lane | Notes |
|------|-----------|-----------|-------|
| 0 | W-D1 | W-U9 then W-U6a (disjoint: main.go / cache.go) | harness lands first; djui group truly parallel |
| 1 | W-D2 (queue.go + daemon.go snapshot) parallel with W-D6 (bot.go only) | W-U5 (resolve.go; needs one flag line from W-U9) | |
| 2 | W-D3 (daemon.go lifecycle + mpvproc.go) parallel with W-D5a (bans.go, banverbs.go, new banfilter.go) | W-U3 (api.go) | |
| 3 | W-D4 (daemon.go restore; needs W-D3 and W-D5a done) | W-U4 (api.go; freezes the state shape W-U8 depends on) | |
| 4 | W-D5b (daemon.go add/resolveOutsideMu) parallel with W-D7 (daemon.go now/list); combinable into one pass | W-U7 (api.go; freezes the 409 shape W-U8 depends on) | |
| 5 | full djgo gate (see below) | W-U2 (api.go) | |
| 6 | — | W-U6b (cache wiring) parallel with W-U8 (static files only) | W-U8 unlocked once W-U4 + W-U7 shapes are frozen |
| 7 | - | W-U1 (rewrite every handler onto djd) | LAST. Needs djgo waves done plus the djgo-side verb gaps it tabulates (JSON state verb, add-local-path, shuffle, restore-with-path) |

## Delegation protocol (how each card is executed)

1. One card = one delegate agent. Dispatch with `delegate_task`; goal = card heading + acceptance; context = the card's Delegation brief verbatim plus the "Repo-wide rules" and "Scratch mpv rig" sections of the relevant workstream file.
2. Children spawn at git HEAD; this working tree has the uncommitted ban feature (bans.go, banverbs.go untracked). Every context must carry absolute paths and forbid worktrees and state-changing git commands.
3. Never run the full djgo test suite until W-D1 lands. djui `go test ./...` is safe. Mutation integration tests run only against a scratch mpv rig (`mpv --idle=yes --keep-open=yes --ao=null --pause --input-ipc-server=<unique scratch sock>`), unique `DJ_*` env per run, unset between runs.
4. Child summaries are self-reports. Verify every completion by reading the diff and running the gate yourself before marking a card done. Grep for each promised change; a child hitting max_iterations can leave a half-applied plan.
5. Landmines that ride in every context: bracketed pkill patterns, pgrep -x mpv only (never -f), cp new && mv -f for binary install (Text file busy), /tmp not writable, strconv.ParseFloat accepts NaN/Inf, package-level identifier collisions between parallel agents, scratch mpv identified via /proc/<pid>/cmdline, never pkill mpv.

## Verification gates

- Per wave, djgo: `gofmt -l .`, `go vet ./...`, `go build`, `go test ./...` (post-W-D1); the card's regression tests must FAIL on pre-fix code and PASS after.
- Per wave, djui: `gofmt -l .`, `go vet ./...`, `go build`, `go test -count=1 ./...`, `node --check static/app.js`.
- After wave 5 (djgo full gate): crash/restart recovery drill on scratch mpv: kill -9 mid-play, djgo restore, assert queue, position, pause, current-track identity preserved; concurrent add+rm+skip+restore stress.
- After wave 7 (unification): CLI, bot, and UI concurrently drive one daemon; all three observe the same queue revision; no direct mpv dial anywhere in djui (grep for the old socket path).
- Final: read-only smoke against production (GET state, no mutations), then deploy via `cp && mv -f` + daemon restart; `djgo restore` brings the queue back.

## Known-open caveats

- All defects confirmed by source analysis; runtime reproduction deliberately skipped (no live playback touched). Every card ships regression tests designed to fail on current code.
- The non-YouTube URL rewrite is confirmed at `resolve.go:120`, but what `yt-dlp --get-id` prints for SoundCloud/Bandcamp URLs is extractor-dependent and unexercised.
- Frontend findings are static analysis plus `node --check` only — browser automation unavailable on Termux; do a manual phone-browser pass after W-U8.
- The audit mark.pos > 0 jump-history finding belongs to djui (api.go), not djgo. Covered by W-U7.
- 65 of 67 djui tests were not audited for encoding defective behavior; the two confirmed bad ones (TestAdvanceTrackKeepsTitleWhenUnchanged, TestStateIdleToleratesPropertyErrors) are corrected inside W-U3/W-U4.

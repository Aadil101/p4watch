# p4watch - fsmonitor for Perforce

[![CI](https://github.com/Aadil101/p4watch/actions/workflows/ci.yml/badge.svg?branch=main)](https://github.com/Aadil101/p4watch/actions/workflows/ci.yml)

A background daemon that answers **"what in my workspace differs from what I last synced?"** for a Perforce client, and serves the answer over a local endpoint in constant time.

Think `git status`, but for Perforce, where the equivalent question is genuinely expensive.

## Why this exists

Perforce is server-authoritative and marks files read-only on disk until `p4 edit`. Any change made *outside* that flow (by a script, a build step, or an AI coding agent writing straight to a file) is invisible to Perforce until a `reconcile`, which stats the entire workspace and compares it against server state. On a large workspace (game and hardware repos run to millions of files) that is slow, because it is both disk-bound and server-bound.

That leaves two options, and both are bad:

| approach | cost on a 100k-file workspace | correctness |
|---|---|---|
| `p4 opened` | ~16 ms | **blind**, only knows what you told the server about via `p4 edit` |
| `p4 reconcile` | ~12 s | correct, but far too slow to call often |

Our daemon is built to be the first thing that is **both correct and cheap to ask**: it keeps a reconciled answer warm and serves it in well under a millisecond, so the question can be asked continuously (from a shell prompt, an editor, or an agent loop after every action) instead of a few times a day.

## How it works

```
                   file events (OS file watch)
                          │  debounced trigger
                          ▼
                  ┌───────────────────────────────────────────┐
   p4 fstat -Ol   │  reconcile pass                           │
  ───────────────▶  depot {size, digest}  ⨯  workspace walk  │
   (server hands  │  → dirty set (size check first,           │
    us digests)   │     hash only files whose size matches)   │
                  │  also runs on a periodic backstop timer   │
                  └──────────────────┬────────────────────────┘
                                     │ cache
                                     ▼
                     ┌────────────────────────────────┐
   shell prompt ───▶│  /summary  → dirty count, O(1)  │
   review UI ──────▶│  /status   → the dirty paths    │
                     └────────────────────────────────┘
```

The server reports a size and content digest for every file at the revision you last synced (`p4 fstat -Ol` with `#have`), so one query supplies the whole depot side of the comparison. A file whose size differs is dirty without being opened. A file whose size matches has to be read and hashed, and in a mostly clean workspace that is nearly all of them. So a full pass is not cheap: it reads the workspace. What is cheap is asking, because the answer is cached, and keeping it fresh, because an edit rechecks only the paths it touched.

**Correctness comes first, speed second.** The daemon caches the result of a full reconcile pass and never reports a confident "clean" that its latest check did not back up. Until a first pass succeeds, the answer is *unknown* (`known: false`). If a later pass or recheck fails, the daemon keeps the last good answer but marks it *stale* (`stale: true`) until one succeeds. A caller must render both differently from clean. A cheap wrong "all clear" is the exact failure this tool exists to avoid.

**Freshness comes from two sources, and only one of them is load-bearing.** A filesystem watch says which paths to look at again, so the answer tracks an edit within about the debounce interval, at a cost proportional to the edit. A periodic *backstop* runs the full pass regardless, so a change that produced no event can never keep the answer wrong for longer than the backstop interval. Events shrink the staleness window; the backstop, not the events, is the correctness guarantee. An idle workspace costs nothing between backstops.

**An event says where to look, never what happened.** The recheck forgets what it knew about each mentioned path (and everything beneath it) and decides again from the disk and the server:

- Undoing an edit, repeating an event, or getting events out of order all lead to the same answer.
- The server is asked for the synced revision each time rather than remembering it, because `p4 sync` changes both sides. Against a remembered baseline, every synced file would look like a local edit.
- A newly dirty file is looked at once more a couple of seconds later. During a sync, a file reaches the disk before the server records that the workspace has it.
- When paths are not enough, the daemon runs the full pass: after dropped events, past 1000 changed paths, after a failed pass, or once the watch itself has failed.

**On Windows, one recursive watch covers the whole workspace** (`ReadDirectoryChangesW` on the root). A watch per directory would hold every directory open, and Windows would then refuse to rename any directory that has subdirectories. The price is a single event buffer for the whole tree, which a fast enough burst can overflow. Windows reports that, and the daemon answers it with a full pass. In testing, a 100k-file sync did not overflow it; creating and deleting 20,000 files in a few seconds sometimes did, and the answer recovered each time. Other platforms use fsnotify.

## Status

Built for Windows, and benchmarked there on a 100k-file workspace. It also runs on Linux and macOS, but hasn't been tried on large workspaces there, and macOS can miss file changes under heavy activity until the next full pass.

Working today:

- Event-driven daemon (`cmd/p4watchd`) with `/summary`, `/status`, `/healthz`.
- Filesystem watch triggers a debounced recheck of just the changed paths; a periodic full pass bounds staleness if an event is missed, and a dropped-events signal forces a full pass immediately.
- Depot comparison via `p4 fstat -Ol`, size-first with hash-on-match.
- Honest failure states (`known` / `stale`) instead of false "clean".
- A shell prompt client (`cmd/p4status`) and a PowerShell prompt that uses it.

Verified on Windows against a 100,005-file workspace with the Perforce server on the same PC (i5-12600K, warm cache). With the backstop effectively off, the dirty set matched `p4 reconcile -n` path-for-path after edits made without `p4 edit`, after restoring them, and after re-syncing 300 files:

| | time |
|---|---|
| `p4 reconcile -n` | 12 to 14.5 s |
| full pass | 5.9 s, plus the depot query |
| recheck of 1 to 7 changed files | ~40 ms |
| edit to updated answer | ~0.55 s, of which 0.5 s is the debounce |

`/summary` itself answers from cache in ~0.7 ms (measured on an earlier version; the endpoint still only reads the cached result).

## Running it

```
go build -o p4watchd ./cmd/p4watchd

./p4watchd \
  -root     C:\path\to\workspace \
  -p4port   localhost:1666 \
  -p4user   you \
  -p4client your_client \
  -backstop 2m \
  -debounce 500ms

curl -s localhost:7778/summary
# {"known":true,"count":10,"age_ms":4120,"depot":100005,...}
```

`-backstop` is the periodic safety-net interval for a full pass, and `-debounce` is how long the watcher waits for edits to settle before rechecking them. Between these, filesystem events drive normal refreshes and the backstop only has to cover changes the event stream misses.

### In your prompt

`p4status` prints the cached answer in a few characters, and gives up after 100 ms so that it never holds up the shell. `shell/prompt.ps1` puts it in front of your PowerShell prompt, inside the workspace only:

```
go build -o p4status.exe ./cmd/p4status
. .\shell\prompt.ps1 -Root C:\path\to\workspace -Exe C:\path\to\p4status.exe

p4:*3 PS C:\path\to\workspace>
```

| shown | meaning |
|---|---|
| `p4:ok` | nothing differs from what you synced |
| `p4:*3` | 3 files differ |
| `p4:*3?` | 3 files differed, but the daemon's latest pass failed |
| `p4:?` | unknown: the daemon is down, still starting, or failing |

Measured in the 100k-file workspace above, it adds about 12 ms to a prompt in Windows PowerShell 5.1 and 16 ms in PowerShell 7 (medians, 32 ms at worst over 1,800 prompts). Nearly all of that is starting a process. The first prompt in a new shell takes longer.

### Tests

The recheck is tested against the full pass: random edits, deletes, directory moves, syncs, and other people's submits, after which both must give exactly the same answer.

## Known gaps (v1 scope)

- **Changes only the server can see.** A Perforce command can change what the workspace has synced without touching a file (`p4 sync -k`, for example). No event reports that, so it can take until the next recheck or backstop to show.
- **Directories above the workspace cannot be renamed while the daemon runs (Windows).** The watch holds the workspace root open, and Windows refuses to rename a directory while anything beneath it is open. Everything inside the workspace can be renamed freely.
- **Very large syncs cause back-to-back full passes.** Past 1000 changed paths the daemon stops rechecking individually. Syncing 100k files (about 3 minutes) caused 17 to 19 of them, and the answer settled 6 to 8 seconds after the sync ended.
- **macOS can miss changes.** fsnotify's kqueue backend holds a file descriptor per file and silently misses some changes under heavy churn, so there the backstop does more of the work.
- **Files already opened in Perforce are included.** A file you opened with `p4 edit` and then changed is reported as dirty, because it does differ from the depot. `p4 reconcile -n` leaves it out, because Perforce already knows about it.
- **Text line-ending normalization.** Perforce stores the digest of the server-normalized form of text files, so a text file with foreign line endings can hash differently here even when Perforce would call it unchanged. Size-based detection is unaffected.
- **Tagged (`-ztag`) output parsing**, not the marshalled `-G` format (a more robust parser is a planned future work).
- **`.p4ignore`, view maps, and filetype special cases** are not yet applied.
- **Scope:** single workspace, **read-only** (status only; no `edit`, `revert`, or `submit`). A wrong read-only tool is annoying; a wrong write tool destroys uncommitted work.
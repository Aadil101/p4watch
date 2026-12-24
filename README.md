# p4watch - fsmonitor for Perforce

[![CI](https://github.com/Aadil101/p4watch/actions/workflows/ci.yml/badge.svg?branch=main)](https://github.com/Aadil101/p4watch/actions/workflows/ci.yml)

A background daemon that answers **"what in my workspace differs from what I last synced?"** in under a millisecond. Think `git status`, but for Perforce, where the same question takes seconds.

## Why

Perforce only knows about a change if you announced it with `p4 edit`. A file changed any other way (by a script, a build step, or an AI coding agent) stays invisible until `p4 reconcile` checks the whole workspace. So you can have a fast answer or a correct one:

| | time to ask, 100k files | sees changes made without `p4 edit`? |
|---|---|---|
| `p4 opened` | ~16 ms | no |
| `p4 reconcile` | ~12 s | yes |
| **p4watch** | **~0.7 ms** | **yes** |

That is cheap enough to ask continuously: from a shell prompt, an editor, or an agent after every step.

## How it works

```
  file events ───▶ recheck the changed paths ───┐
                                                ├──▶ cached answer ──▶ /summary, /status
  every 2 min ───▶ full pass over everything ───┘
```

Both paths compare files on disk with the size and digest Perforce holds for the revision you synced. A file whose size rules out a match has changed. Any other file has to be read and hashed. Text files are first converted back to the form Perforce stores, because syncing on Windows turns LF line endings into CRLF.

- **Asking is cheap** because the answer is already cached.
- **Staying fresh is cheap** because an edit rechecks only the paths it touched. A full pass is not cheap: it reads nearly every file.
- **Events say where to look, never what happened.** Each recheck decides again from the disk and the server, so repeated or out-of-order events do no harm.
- **The full pass is the correctness guarantee.** Events can be missed, so it runs on a timer regardless, and immediately if the system reports that events were dropped.
- **It never guesses "clean".** Before the first pass succeeds, the answer is *unknown* (`known: false`). If a later check fails, the last answer is kept but marked *stale* (`stale: true`).

## Running it

You need Go and the `p4` command, already logged in.

```
go build -o p4watchd.exe ./cmd/p4watchd

.\p4watchd.exe -root C:\path\to\workspace -p4port localhost:1666 -p4user you -p4client your_client

curl.exe -s localhost:7778/summary
# {"known":true,"count":10,"age_ms":4120,"depot":100005,...}
```

`/summary` gives the count and `/status` lists the files. Run with `-h` for the timing options.

### In your prompt

```
go build -o p4status.exe ./cmd/p4status
. .\shell\prompt.ps1 -Root C:\path\to\workspace -Exe C:\path\to\p4status.exe

p4:*3 PS C:\path\to\workspace>
```

| shown | meaning |
|---|---|
| `p4:ok` | nothing differs from what you synced |
| `p4:*3` | 3 files differ |
| `p4:*3?` | 3 files differed, but the daemon's latest check failed |
| `p4:?` | unknown: the daemon is down, still starting, or failing |

It appears only inside the workspace, and gives up after 100 ms so that it never holds up the shell.

## Results

Measured on Windows with a 100,005-file workspace, the Perforce server on the same PC (i5-12600K), and a warm cache:

| | time |
|---|---|
| `p4 reconcile -n` | 12 to 14.5 s |
| asking the daemon (`/summary`, measured on an earlier version) | ~0.7 ms |
| edit to updated answer | ~0.55 s, of which 0.5 s waits for edits to settle |
| full pass | 5.9 s, plus the depot query |
| added to a PowerShell prompt | 12 to 16 ms (median), mostly process startup |

With the periodic full pass effectively off, the answer matched `p4 reconcile -n` path for path after edits made without `p4 edit`, after undoing them, and after re-syncing 300 files. That workspace held only binary files. Text, UTF-8, UTF-16, and symlinks are checked against `p4 reconcile` by automated tests, under every `LineEnd` setting. Other tests make random edits, moves, and syncs, then require a recheck and a full pass to agree exactly.

## Known gaps

p4watch is read-only and covers one workspace. It is built for Windows. It also runs on Linux and macOS, but hasn't been tried on large workspaces there.

**The answer can differ from `p4 reconcile`:**

- Files opened with `p4 edit` and then changed count as different here. `p4 reconcile -n` leaves them out.
- `.p4ignore` and view maps are not applied yet, so ignored files and files outside the view count as added.
- Two rarer file types can look changed when they are not: `unicode` in a character set other than UTF-8, and `apple`.

**The answer can lag:**

- A command that changes only the server's records (such as `p4 sync -k`) produces no file event, so it can take until the next full pass to show.
- macOS can miss file events under heavy activity, also until the next full pass.
- Past 1000 changed paths at once, the daemon runs full passes instead of rechecks, so a very large sync triggers several in a row.

**On Windows,** folders above the workspace can't be renamed while the daemon runs. Folders inside it can.

Design decisions are recorded in [`docs/adr`](docs/adr).

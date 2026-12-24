# p4watch - fsmonitor for Perforce

[![CI](https://github.com/Aadil101/p4watch/actions/workflows/ci.yml/badge.svg?branch=main)](https://github.com/Aadil101/p4watch/actions/workflows/ci.yml)

A background daemon that answers **"what in my workspace differs from what I last synced?"** in under a millisecond. Think `git status`, but for Perforce, where the same question takes seconds.

## Why

Perforce only knows about a change if you announced it with `p4 edit`. A file changed any other way (by a script, a build step, or an AI coding agent) stays invisible until `p4 reconcile` checks the whole workspace. So you can have a fast answer or a correct one:

| | time to ask, 100k files | sees changes made without `p4 edit`? |
|---|---|---|
| `p4 opened` | ~16 ms | no |
| `p4 reconcile` | ~13 s | yes |
| [p4-fast-reconcile](https://github.com/Brickadia/p4-fast-reconcile) | ~1.4 s | yes |
| **p4watch** | **~0.5 ms** | **yes** |

That is cheap enough to ask continuously: from a shell prompt, an editor, or an agent after every step. p4-fast-reconcile is a big improvement if you reconcile a few times a day, but it still looks at every file each time, so it is too slow for a prompt that appears after every command.

## How it works

```
  file events ───▶ recheck the changed paths ───┐
                                                ├──▶ cached answer ──▶ /summary, /status
  every 2 min ───▶ full pass over everything ───┘
```

Both paths compare files on disk with the size and digest Perforce holds for the revision you synced. A file whose size rules out a match has changed. Any other file has to be read and hashed. Text files are first converted back to the form Perforce stores, because syncing on Windows turns LF line endings into CRLF. Files that Perforce would not let you add, because of `.p4ignore` or the workspace's view, are left out.

- **Asking is cheap** because the answer is already cached.
- **Staying fresh is cheap** because an edit rechecks only the paths it touched. A full pass is not cheap: it reads nearly every file.
- **Events say where to look, never what happened.** Each recheck decides again from the disk and the server, so repeated or out-of-order events do no harm.
- **The full pass is the correctness guarantee.** Events can be missed, so it runs on a timer regardless, and immediately if the system reports that events were dropped.
- **It never guesses "clean".** Before the first pass succeeds, the answer is *unknown* (`known: false`). If a later check fails, or a change has waited more than about 3 seconds to be checked, the last answer is kept but marked *stale* (`stale: true`).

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
| `p4:*3?` | 3 files differed, but newer changes are not checked yet, or the latest check failed |
| `p4:?` | unknown: the daemon is down, still starting, failing, or catching up |

It appears only inside the workspace, and gives up after 100 ms so that it never holds up the shell.

## Results

Measured on Windows with 100,000 files, mostly text, the Perforce server on the same PC (i5-12600K), and the files already in memory:

| | time |
|---|---|
| `p4 reconcile -n` | ~13.4 s |
| full pass | ~7.4 s |
| both, right after a full sync | ~24 s and ~16 s |
| recheck after editing one file | 30 to 40 ms, plus 0.5 s for edits to settle |
| asking the daemon (`/summary`) | ~0.5 ms |
| added to a PowerShell prompt | 12 to 16 ms (median), mostly process startup |

Both tools are slower right after a sync, most likely because antivirus scans each new file when it is first opened.

p4-fast-reconcile was measured separately on the same PC, with 100,000 binary files and its cache already filled.

**With a distant server,** asking takes the same time, because it never contacts the server. Rechecks do slow down. This was simulated on a Mac with 20,000 text files and added network delay:

| added round trip | asking | recheck after one edit | full pass | `p4 reconcile -n` |
|---|---|---|---|---|
| none | ~0.1 ms | ~45 ms | ~0.5 s | ~0.5 s |
| 50 ms | ~0.1 ms | ~200 ms | ~0.8 s | ~1.2 s |
| 100 ms | ~0.1 ms | ~350 ms | ~1.2 s | ~2.4 s |

With the periodic full pass effectively off, the answer matched `p4 reconcile -n` path for path when freshly synced, after 300 files were touched without `p4 edit`, and after they were restored. Automated tests also compare the two on text, UTF-8, UTF-16, and symlinks under every `LineEnd` setting, and on ignored files. Other tests make random edits, moves, and syncs, then require a recheck and a full pass to agree exactly.

## Known gaps

p4watch is read-only and covers one workspace. It is built for Windows. It also runs on Linux, but hasn't been tried on large workspaces there. On macOS it only suits small ones: the file watcher keeps every file open, and at around 60,000 files the daemon ran out and stopped answering.

**The answer can differ from `p4 reconcile`:**

- Files opened with `p4 edit` and then changed count as different here. `p4 reconcile -n` leaves them out.
- Two rarer file types can look changed when they are not: `unicode` in a character set other than UTF-8, and `apple`.

**The answer can lag:**

- A command that changes only the server's records (such as `p4 sync -k`, or editing the workspace's view) produces no file event, so it can take until the next full pass to show.
- Editing an ignore file applies at once if its name contains `p4ignore`. Under any other name, it applies at the next full pass.
- macOS can miss file events under heavy activity, also until the next full pass.
- Past 1000 changed paths at once, the daemon runs full passes instead of rechecks, so a very large sync triggers several in a row. So can a large build, even if all its output is ignored. The answer is marked stale meanwhile.

**Load on a shared server is untested.** Each daemon asks the server about every synced file every 2 minutes, which takes about 0.8 s for 100,000 files. With many users, raise `-backstop`. The cost is that a missed change can go unnoticed for longer.

**On Windows,** folders above the workspace can't be renamed while the daemon runs. Folders inside it can.

Design decisions are recorded in [`docs/adr`](docs/adr).

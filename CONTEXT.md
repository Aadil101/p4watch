# p4watch domain language

The vocabulary this project uses. Perforce overloads several of these, and two
are coined here, so prefer the definition below over the ambient Perforce
meaning. Use these terms in code, comments, commits, and issues.

## Coined here

- **re-anchor**: a full reconcile pass over the whole workspace, whatever
  started it: the backstop, dropped events, or too many changes to recheck one by
  one. It is *not* `p4 reconcile`. Say "re-anchor", never "reconcile", so the
  daemon's work is never confused with the Perforce command.
- **recheck**: deciding again, from disk and depot state, only the paths that
  filesystem events mentioned and whatever is beneath them. The cheap path. It
  must always give the answer a re-anchor would.
- **confirm**: a second recheck of newly dirty files shortly after the first,
  because a sync writes a file before the server records it.
- **backstop**: the periodic pass that runs regardless of events. It is the
  correctness guarantee: it bounds how long a missed event can keep the answer
  wrong. Events shrink the staleness window; the backstop is what makes the
  window finite.
- **the answer**: the cached reconcile result the daemon serves. Callers ask
  for the answer; they never trigger a pass.

## Overloaded by Perforce, pinned here

- **client**: Perforce uses this for the connection, the workspace name
  (`P4CLIENT`), and the workspace itself. In this codebase, `Client` is the
  connection struct; the workspace name is the `Client.Client` field, and the
  on-disk location is `Client.Root`. In prose, say **workspace** for the files on
  disk and **client name** for the `P4CLIENT` string. Never bare "client" in
  prose.
- **reconcile**: bare, this means the Perforce command `p4 reconcile`. For what
  the daemon does, say **reconcile pass** or **re-anchor**.
- **depot state**: the server's view of what every file should be: size plus
  content digest at the revision the workspace last synced (`#have`), from
  `p4 fstat -Ol`. Not the head revision: another user's submit is not a local
  change. Not "server state", not "remote".

## Core terms

- **dirty set**: the files that differ from depot state, leaving out new files that
  are **unaddable**: ignored (`.p4ignore`) or outside the workspace's view. The
  daemon's output.
- **settled**: a file whose clean or dirty verdict has been decided. A size that
  rules out a match settles it as dirty without opening it; otherwise it must be
  hashed, in its stored form. In a mostly clean workspace a re-anchor hashes
  nearly every file.
- **stored form**: a file's content as the server keeps it, with LF line endings
  and text in UTF-8. Depot state describes this form. Syncing converts it to suit
  the workspace, so what is on disk is converted back before comparing.
- **known**: whether a reconcile pass has ever succeeded. `known: false` means
  *unknown*, and a caller MUST render it differently from clean. A cheap wrong
  "all clear" is the failure this tool exists to prevent, so never describe an
  unknown answer as clean, empty, or zero.
- **stale**: the answer is the last good one and may be missing changes, because the
  latest pass or recheck failed, events were dropped, or a known change has waited
  too long to be checked. Cleared once a pass or recheck has caught up. Distinct from unknown,
  and a stale "clean" must not be shown as clean.
- **debounce**: how long the watcher waits for edits to settle before
  re-anchoring.

## Vocabulary to avoid

- "sync": means something specific and different in Perforce (`p4 sync` pulls
  from the server). This daemon never syncs.
- "scan" / "index": vague about whether the server was consulted. Say
  **reconcile pass** or **workspace walk**.

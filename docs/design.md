# Design notes

This documents the choices that aren't obvious from reading the code:
why the dependencies are what they are, the state table the sync loop is
built around, how a conflict is actually resolved end to end, and what the
generated launchd agent looks like.

## Dependencies

- **System `git` CLI via `os/exec`**, not `go-git` or `libgit2`. gitloop
  needs `merge`, `merge --abort`, and index stages during a conflict
  (`git show :2:<path>` / `:3:<path>`) — all exactly as the system git
  implements them. A Go git library would mean re-implementing or
  approximating that behavior; shelling out gets it for free and stays
  compatible with whatever git config (credential helpers, hooks) the user
  already has. Any git from 2.29 onward will do — see "Why fetch doesn't
  write FETCH_HEAD" for the single flag that sets that floor.
- **FSEvents via cgo** for file watching on macOS, and
  **`github.com/fsnotify/fsnotify`** elsewhere. See "File watching" below.
- **`go.yaml.in/yaml/v3`** for config parsing. Config is a small, mostly-flat
  structure; a full config framework would be more machinery than the
  problem needs.
- **`golang.org/x/sys/unix`** for `flock` (`unix.Flock`), used by the save
  lock (see "Status file" below) to coordinate with another process writing
  to the same repository. The standard library has no portable advisory
  file locking primitive.

No other third-party dependencies. `internal/statemachine` and
`internal/commitmsg` are pure Go with no dependencies at all, by design —
see "Package boundaries" below.

## Package boundaries

- `internal/statemachine` — decides *what* to do (classify ahead/behind
  counts, map to an action, guard against an in-progress rebase/merge).
  Pure functions over inputs the caller already has; no `os/exec`, no I/O
  beyond a filesystem stat in `PreCheck`. This is what makes exhaustive
  table tests possible.
- `internal/gitcmd` — runs git and parses its output into structs. Knows
  nothing about *when* to call anything.
- `internal/commitmsg` — pure formatting (host + time + change summary ->
  string). No git or filesystem access; testable with plain data.
- `internal/config` — YAML -> validated `Config`, defaults applied, `~`
  expanded. No knowledge of git or the daemon loop.
- `internal/treewatch` — reports that something outside `.git` changed in a
  working tree. The only package that knows which OS it runs on for that, and
  the only one with cgo in it. No knowledge of git beyond the `.git` name.
- `internal/daemon` — the only package that wires the others together:
  the file watch, debounce timers, per-repository goroutines, conflict recovery,
  status persistence. It depends on a `GitClient` interface (satisfied by
  `gitcmd.Runner`) rather than `gitcmd` directly, so tests drive the loop
  against an in-memory fake instead of a real checkout.

### File watching

macOS must not use fsnotify here. Its kqueue backend opens a descriptor for
every file in every watched directory, so a large enough repository exhausts
not only the process's limit but the system-wide table, and unrelated
processes crash. An FSEvents stream covers a whole tree with a number of
descriptors that doesn't depend on what the tree holds, and starts without
walking it.

The binding is a small one of our own. `github.com/fsnotify/fsevents` also
needs cgo, has had no commits since May 2024, and doesn't check for a stream
that could not be created. `github.com/ebitengine/purego` would avoid cgo, but
by standing in for the Go runtime's own cgo support, which ties the build to
Go runtime internals that change between releases — a poor trade for a program
installed with whatever Go the user has. The price of cgo is that installing
needs a C compiler; without one the build fails rather than producing a daemon
that can't watch.

FSEvents differs from fsnotify in ways the binding has to absorb:

- It reports real paths, with symlinks followed and letter case as on disk,
  however the root was spelled. The root is resolved the same way first, so
  that the search for `.git` can be limited to the part below it.
- It may merge or drop events and say only that it did. That counts as a
  change: a cycle that finds nothing costs little, a missed edit waits for the
  next interval.
- It watches a path rather than a directory, and says nothing about the root
  being moved or replaced unless asked. The watch asks, ends with an error when
  it happens, and the retry resolves the path again.

**The watch is an accelerator, not a precondition.** It runs in its own
goroutine per repository (`fileWatch`), next to `runRepoLoop`, and the two
share only a one-slot "something changed" signal. When the watch can't start
or dies, the loop keeps running interval and on-demand cycles, and the watch
alone is retried with backoff. A watch that comes back signals a change, since
nobody saw what happened while it was down.

### Workflow contracts

The legacy `mode` values remain supported, but new configurations may use a
nested `workflow` tag. The workflow contracts are:

- `auto-commit-sync` — the existing auto-commit, fetch, integrate, and push
  behavior.
- `auto-commit-only` — the existing local auto-commit behavior.
- `committed-sync` — transport commits that already exist, without ever
  staging or creating a commit.
- `pull-only` — fast-forward to upstream, without ever creating a commit or
  pushing.

`committed-sync` fetches on every cycle, pushes an ahead branch even when the
working tree is dirty, fast-forwards whenever git is willing to, and refuses
diverged histories. It never creates a merge commit: a human must resolve a
divergence before gitloop can transport the resulting commits.

`pull-only` shares `committed-sync`'s fast-forward path and leaves out the
push. It is a workflow rather than a `push: false` setting because a workflow
names a contract: the setting would need a meaning, or a rejection, under every
other workflow, and `committed-sync` without a push would no longer sync.
Its `branch` is required: following whatever is checked out would move a
detached HEAD to the remote's default branch, and fail on every local branch
not published yet.

### Remote command lifetime

The daemon owns the timeout policy and passes a bounded context only to fetch
and push. `internal/gitcmd` owns process cleanup: it starts remote commands in
a new process group, sends TERM on cancellation, then sends KILL to surviving
members after a grace period or once Git itself has exited. The group boundary
matters because Git delegates network I/O to transports such as SSH; killing
only Git can leave that child alive indefinitely.

`remote_timeout` is the point at which termination begins, not the final return
deadline. A remote operation may take the short TERM grace and pipe-drain delay
beyond it before the repository loop resumes.

The same bounded pipe wait also applies after a successful Git exit, so a
detached helper that inherits stdout or stderr cannot hold the repository loop
open indefinitely. Git's successful exit remains the operation result.

Local operations have no generic deadline. Interrupting commit or merge can
leave the index or working tree in an intermediate state, while a failed
remote operation can safely be retried from repository state on the next
cycle.

### Why fetch doesn't write FETCH_HEAD

A daemon fetching every minute shares `.git` with a human running `git pull`
in the same checkout, and FETCH_HEAD is where the two collide. `git pull` is
fetch-then-integrate, and the integrate half learns what to merge or rebase
onto by reading the FETCH_HEAD its own fetch just wrote. Git truncates and
rewrites that file instead of replacing it atomically, so a gitloop fetch
landing inside that window leaves pull reading a file with two mergeable
entries in it, and pull aborts with `Cannot rebase onto multiple branches`
(or `Cannot fast-forward to multiple branches`) over a repository where
nothing is actually wrong. It is rare, unreproducible on demand, and reads as
a corrupted checkout to whoever hits it.

`git fetch --no-write-fetch-head` removes gitloop as one of the two writers.
Nothing here wants the file: the daemon never reads FETCH_HEAD, and
classifies the branch against the upstream ref by name
(`git rev-list --left-right --count <branch>...<remote>/<branch>`), so
suppressing the file costs nothing and leaves the remote-tracking refs
updated just the same.

Git has no config key for this, only the flag, which is what sets the oldest
git gitloop runs on: 2.29 (2020-10).

### Why git decides whether a fast-forward is safe

Requiring a clean working tree is the obvious rule and the wrong one: on a
shared checkout some file is almost always uncommitted, so the branch stays
behind upstream indefinitely even though the incoming commits rewrite nothing
the user is editing. `git merge --ff-only` already refuses precisely — and
only — when checking out the incoming tree would overwrite a modified or
untracked path, and it validates every path before writing any of them, so a
refusal leaves the checkout exactly as it was.

`runFastForwardPhase` therefore just runs the merge and reads the outcome.
Predicting the answer first — intersecting `git status --porcelain` against
`git diff --name-only` — was tried and dropped, and is worth not
re-inventing. It re-implements git's unpack-trees check from two commands
that don't agree on how to spell a path: `git status --porcelain` C-quotes
anything containing a space, `git diff --name-only` doesn't, so `sp ace.md`
never matches itself and the intersection quietly comes up empty for exactly
the filenames a notes vault is full of. Untracked directories, which status
collapses to a single `dir/` line, are a second such seam. And the prediction
buys nothing: a refused merge costs one cheap local command, and its error
already names every path in the way. Skipping it also removes a
check-then-act window — the merge is atomic where a status check followed by
a merge is not.

A refusal is attributed by asking `git status --porcelain` afterwards: a dirty
tree earns `blocked_reason: dirty-working-tree`, and anything else keeps the
raw git error. That is a labeling decision, not a safety one, so it needs no
parsing of git's localizable message.

`MergeFF` runs with `--no-autostash` to keep that refusal from being
reinterpreted by the user's own git config. Under `merge.autostash = true`, git
stashes the conflicting changes, fast-forwards, fails to reapply them, and
**exits 0** — handing the daemon a successful merge whose working tree holds
conflict markers and whose stash holds the user's work. No `MERGE_HEAD` is
written, so `PreCheck` would not catch it on the next cycle either. The
override is the flag rather than `-c merge.autoStash=false` because
`branch.<name>.mergeOptions` can also ask for autostash, and wins over the
config key.

The one thing neither gitloop nor git guards: a locally-kept file matched by
`.gitignore` is silently overwritten if upstream starts tracking that path.
Git considers ignored files expendable, and `git status --porcelain` doesn't
report them, so the situation is invisible from here. This predates the
change above — a clean-tree rule doesn't help, since the overwrite happens on
whichever cycle finds the tree clean.

## Sync state table

After `git fetch`, `git rev-list --left-right --count <branch>...<remote>/<branch>`
gives (ahead, behind), classified into 4 states with one action each:

| ahead | behind | state    | action              |
|------:|-------:|----------|---------------------|
| 0     | 0      | Equal    | no-op               |
| >0    | 0      | Ahead    | push                |
| 0     | >0     | Behind   | fast-forward merge  |
| >0    | >0     | Diverged | merge, then push    |

Before any of this runs, `statemachine.PreCheck` stats `.git/rebase-merge`,
`.git/rebase-apply`, and `.git/MERGE_HEAD` (following the `gitdir:`
indirection for worktrees). If any exist, the cycle is skipped entirely —
gitloop never touches a repository that a human (or another tool) is in the
middle of operating on. gitloop itself never leaves a rebase in progress
(it doesn't use `git rebase` at all), so a rebase marker found here always
means an external tool or a person started one by hand.

Reusing the same cycle (guard -> fetch -> commit-if-dirty -> classify -> act)
for all three triggers — settle timer, max-wait timer, and the periodic
fetch tick — is deliberate. The commit step is a no-op on a clean working
tree, so "fetch periodically to notice remote changes" doesn't need a
separate code path from "the user just saved a file."

**Commit-only repositories stop after the commit step.** `mode:
commit-only` (`config.ModeCommitOnly`) makes `runRepoLoop` run
guard -> commit-if-dirty and nothing else: no fetch, no classification
against the table above, no push. The daemon also selects this mode when
`mode` was omitted and `git remote` reports no configured remotes. A
repository with no remote would otherwise fail `git fetch` every cycle — the
auto-commit itself would still land, since fetch failure is deliberately
non-fatal (see "Save lock" below), but `last_error` would never clear and
`last_successful_sync_at` would never advance.

An explicit `mode: sync` remains a loud choice: a typo'd remote name or a
repository with no remotes stays a fetch failure instead of silently
downgrading to local-only commits. The periodic timer keeps running in
commit-only mode: with nothing to fetch it becomes the safety net for
working-tree changes the watcher missed.

**Committed-sync repositories stop before the commit step.** They still fetch
and classify the local branch, but only take these actions: no-op for Equal,
push for Ahead, an attempted fast-forward for Behind, and a reported blocked
state for a refused fast-forward or for Diverged. This mode is stricter than a
generic `auto_commit: false` flag: it prevents a future integration policy
from silently creating merge commits under a workflow whose contract is that
commits are human-created.

**Pull-only repositories follow the same path, with Ahead as a no-op.**
Unpushed commits are an expected state of a checkout someone works in, so the
cycle succeeds. A checked-out branch other than the configured one is still an
error, as in committed-sync: the branch the user asked to keep current is
falling behind, and an idle status would hide that.

## Conflict flow

`Diverged` maps to `merge, then push`. gitloop never uses `git rebase` or
`git reset --hard`: a vault-app contract this daemon must respect forbids
rewriting history internally, and `reset --hard` in particular used to
discard every local commit down to upstream on a conflict — including
commits to files that had nothing to do with the conflict. A merge only
ever touches the files it can't auto-resolve, so non-conflicting local
commits are always preserved as part of the merge commit.

`git merge --no-ff --no-edit <upstream>` either fast-forwards (never
actually reachable here, since Diverged means neither side is an ancestor
of the other; `--no-ff` just makes that explicit so git doesn't ask which
mode was intended) or creates a merge commit. If it stops on a conflict,
control passes to `resolveConflicts`, which — unlike a rebase, where each
replayed commit can conflict in turn — sees every conflicting file in one
shot and resolves the whole set in a single pass:

```
merge reports conflict
        │
        ▼
policy == claude AND claude CLI + ANTHROPIC_API_KEY available?
        │                                   │
       yes                                  no
        │                                   │
        ▼                                   ▼
run `claude -p` per conflicted file    (fall through to backup)
check markers gone, `git add`
        │
   all files clean?
    │        │
   yes       no ──► record last_ai_resolve_error
    │        │
    ▼        ▼
commit the merge               back up ours/theirs per file, then
(phase stays "idle",           accept upstream per file — `git checkout
 last_ai_resolve_at stamped,   --theirs` + `git add`, or `git rm` where
 message prefixed              upstream deleted it — commit the merge
 "[ai-resolved]")              (phase becomes "conflict")
    │                                   │
    ▼                                   ▼
   push  ◄────────────────────────────────┘
```

**Why accept theirs instead of ours:** upstream has already been pushed and
may be visible to other devices, so it's the version of record; the local
("ours") side is still-unshared and would otherwise be silently discarded
by taking upstream's content, so it's rescued into a backup file instead.
Nothing is lost either way: both sides' content is preserved in the backup
files, and the commit that introduced the local side stays reachable in
`git log`/`git reflog`. This also keeps the repository from re-diverging —
because the merge (with theirs accepted) actually completes and gets
pushed, the next cycle sees a clean Equal/Ahead state instead of hitting
the identical conflict again.

**When a side deleted the file** (a modify/delete conflict) only the surviving
side gets a backup — a deletion has no content to write. If it was upstream
that deleted, there is no incoming version to check out and
`git checkout --theirs` fails outright; accepting upstream then means applying
that deletion with `git rm`, which settles the conflict so the merge can be
committed.

Finishing the merge is the part that matters. Aborting leaves the backups
untracked, and `merge --abort` does not remove untracked files, so the next
cycle commits them, hits the identical conflict, and writes another set under
a fresh timestamp — one more per cycle, forever, on a branch that never
converges. Every bail-out in the backup path therefore deletes the backups it
wrote before aborting.

Which shape a conflict has is read from `git ls-files -u`, not from a failure
to read content: `ShowStage` runs the path's smudge filter, so a locked
git-crypt key makes a present stage unreadable. Treating that as "the other
side deleted it" would delete a file upstream still has. For the same reason,
a local side that exists in the index but cannot be read aborts the cycle
rather than accepting upstream over content no backup rescued — the local
commit carrying it is only reachable through the losing parent of a merge,
which a path-limited `git log` skips by default.

**Ours vs. theirs naming**: during a merge (unlike a rebase, where the
convention is inverted), "ours" (index stage 2) is the local branch and
"theirs" (stage 3) is the branch being merged in — i.e. upstream. The
backup filenames follow that same convention, since they come straight from
`git show :2:<path>` / `:3:<path>`.

**Claude availability check requires both** `ANTHROPIC_API_KEY` being set
and `claude` being on `PATH`. Either missing means the `claude` policy is
treated as unavailable for that cycle and falls back to `backup` — it never
partially attempts a claude resolution. Either path finishes with a plain
`git commit` (not `git merge --continue` — they're equivalent once
`MERGE_HEAD` exists and the index is fully staged, but `commit` lets
gitloop supply its own message).

**AI-resolved commits are marked, not just logged**: a successful claude
resolution's commit message gets a `[ai-resolved]` prefix (see
`commitmsg.BuildConflictResolution`), naming the outcome rather than the
model so the marker doesn't need to change if the resolver behind
`on_conflict: claude` ever does. This is the only way to tell an
AI-resolved merge apart from a human/backup one after the fact by reading
`git log` alone. `tryResolveWithClaude` also reports success/failure to the
status file (`last_ai_resolve_at` / `last_ai_resolve_error`) independently
of the cycle-level `last_error`, because a `claude` policy that has quietly
started failing every cycle (e.g. an expired `ANTHROPIC_API_KEY` under
launchd) still falls back to `backup` and completes the cycle "successfully"
— `last_error` alone would never surface that.

## launchd agent

`gitloop install` writes `~/Library/LaunchAgents/dev.kohii.gitloop.plist`
(see `cmd/gitloop/launchagent.go`, `buildPlist`) and registers it with
`launchctl bootstrap gui/<uid> <plist path>`:

```xml
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>Label</key>
	<string>dev.kohii.gitloop</string>
	<key>ProgramArguments</key>
	<array>
		<string>/absolute/path/to/gitloop</string>
		<string>run</string>
		<string>--config</string>
		<string>/absolute/path/to/config.yaml</string>
	</array>
	<key>RunAtLoad</key>
	<true/>
	<key>KeepAlive</key>
	<true/>
	<key>StandardOutPath</key>
	<string>/Users/<you>/Library/Logs/gitloop.log</string>
	<key>StandardErrorPath</key>
	<string>/Users/<you>/Library/Logs/gitloop.log</string>
</dict>
</plist>
```

One agent, one process, regardless of how many repositories are configured
— multi-repo support lives entirely inside the daemon (one goroutine per
repository), not in the launchd layer. `KeepAlive` restarts the process if
it crashes; `gitloop uninstall` runs `launchctl bootout gui/<uid>/dev.kohii.gitloop`
and removes the plist. `gitloop reload` validates the config path stored in
the plist and uses `launchctl kickstart -k` to restart the existing agent
without rewriting its registration.

## Status file

The daemon writes `~/Library/Application Support/gitloop/status.json`
(atomically: write to `.tmp`, then rename) after every sync cycle, plus on
a fixed heartbeat independent of any cycle, so `gitloop status` — or any
other process, e.g. a notes-app server sharing the repository — can read
gitloop's state without talking to the running daemon over IPC. Multiple
repositories share one file, keyed by repository path, guarded by a mutex
inside the daemon process. Application Support is used rather than
`~/Library/Caches` because macOS may purge the latter at any time, and this
file needs to be durable enough for another process to rely on it for
crash/staleness detection.

**Top-level fields** (not per-repository):

- `pid` — the daemon's own process ID, written once at startup.
- `last_heartbeat_at` — stamped every 5 seconds by `Daemon.runHeartbeat`, a
  goroutine independent of every repository's sync loop. A consumer
  combines this with `pid` to tell "gitloop crashed" apart from "gitloop is
  just idle or backed off": if `last_heartbeat_at` is stale or `pid` no
  longer exists, treat gitloop as not running regardless of what any
  individual repository's `phase` last said.

**Per-repository fields** (`repos[<path>]`):

- `phase` — `"idle"`, `"syncing"`, or `"conflict"`. `runRepoLoop` sets
  `syncing` immediately before the local write/integration phase and
  resolves it to `idle` or `conflict` when the cycle ends — `conflict` if
  the cycle just committed a backup-and-accept-theirs merge (see "Conflict
  flow"), or if `PreCheck` found a rebase/merge already in progress;
  `idle` otherwise, including on a plain error. A writer sharing the
  repository is expected to treat `syncing`/`conflict` as "don't touch the
  working tree right now".
- `last_successful_sync_at` — stamped only when a full cycle (fetch through
  push, or a no-op because nothing needed syncing) completes without error.
  Unlike `last_error`, which only reflects the most recent cycle, a
  long-stale value here is a sign that syncing has quietly stopped working
  (e.g. expired push credentials) even if nothing is visibly failing loudly.
- `last_commit` / `last_push` / `last_error` / `updated_at` — unchanged
  from before: timestamps of the last auto-commit and push, the most recent
  cycle's error (or a `"skipped: ..."` guard/lock reason), and when the
  entry was last written.
- `watch_error` — why the file watch is down, absent while it is up. Separate
  from `last_error` because the interval cycles that go on without the watch
  succeed, and would clear it.
- `blocked_reason` — a concise reason a committed-sync or pull-only cycle
  deliberately stopped, such as `dirty-working-tree`, `diverged-history`, or
  `operation-in-progress`. It is cleared by the next cycle that completes
  without a block.
- `last_ai_resolve_at` / `last_ai_resolve_error` — the `on_conflict: claude`
  path's own success/failure, stamped by `tryResolveWithClaude` independently
  of `last_error`. `last_ai_resolve_at` advances only when claude actually
  produces a clean, marker-free resolution; `last_ai_resolve_error` holds the
  reason for the most recent failed attempt and is cleared on the next
  success. `gitloop status` surfaces this as a `LAST_AI_RESOLVE` column
  (the error takes priority over the timestamp when both would apply).

## Save lock: coordinating with another writer

Some deployments have a second process writing directly to the same
working tree — for example, a notes-app server handling explicit saves
while gitloop handles background sync. Both sides need to avoid touching
the tree at the same time, so gitloop treats an advisory lock file as a
handshake:

- `Repository.SaveLockPath` (config key `save_lock_path`) is empty by
  default, which disables the whole mechanism; repositories with such an
  external writer set it explicitly to a path both sides agree to hold.
- Each cycle is split by `runRepoLoop` into three phases so the save lock
  is only held for the part that actually touches the working tree:
    1. **Pre-fetch (no lock)**: `PreCheck` + `git fetch`. Fetch is a network
       round-trip that only writes under `.git/`, so blocking an external
       writer on it would be pure latency for no safety win. A failed fetch
       does *not* abort the cycle: the daemon still acquires the lock and
       runs the commit phase, so local edits are captured even when the
       laptop is offline; only the integrate + push phases are skipped in
       that case, and the fetch error surfaces via `last_error`.
    2. **Commit + integrate (lock held)**: acquire the save lock via
       `acquireSaveLockWithRetry` (`internal/daemon/savelock.go`);
       auto-commit any dirty changes, classify against the freshly fetched
       upstream, and merge or fast-forward if the local branch is behind
       or diverged (running the conflict-resolution policy on a conflict).
       Every step here writes to the index or the working tree, so the
       lock is what keeps an external writer out. `lock.release()` runs
       via `defer` in addition to being called explicitly at the end of
       the phase, so a panic inside a merge or conflict-resolution step
       can't leak the flock and deadlock every subsequent cycle.
       In `committed-sync` and `pull-only`, this phase only attempts a
       fast-forward; it never stages, commits, or merges.
    3. **Push (lock released)**: push if the state was Ahead or Diverged,
       unless the workflow is `pull-only`.
       Like fetch, this is network I/O that doesn't touch the working
       tree; holding the lock across a slow push would just delay the
       external writer.
- If the save lock is held by the other writer when the commit/integrate
  phase tries to acquire it, `acquireSaveLockWithRetry` retries a few
  times (waiting `Settle` between attempts) and then the cycle is skipped
  entirely, leaving `last_error` as `"skipped: save in-flight"` without
  touching `phase`. The next trigger (file change or fetch timer) tries
  again from scratch.
- `phase` is only advanced to `syncing` once the commit/integrate phase
  begins — during the pre-fetch phase `phase` stays at its previous
  resting value (usually `idle`). It is dropped back to `idle` the moment
  the commit/integrate phase releases the lock, *before* the push runs,
  so an external observer sees `syncing` for exactly the interval an
  external writer actually needs to stay out of the tree — nothing more.
- The lock is released as soon as the commit/integrate phase finishes; it
  does not stay held during the push phase or the settle/debounce window
  that precedes the next trigger. A push failure surfaces via `last_error`
  but leaves `phase` at `idle`: the working tree is clean and the next
  trigger will retry naturally.
- The other writer is expected to hold the same lock (also non-blocking,
  so it never gets stuck queuing behind gitloop) for the duration of its
  own writes. `gitloop lock hold <path>` (`cmd/gitloop/lock.go`) is a
  ready-made helper for that: the external writer spawns it as a child
  process, waits for the line `"acquired\n"` on stdout, does its writes,
  and closes the child's stdin (or exits) to release. The flock is bound
  to the file descriptor, so an unclean exit still frees it. The other
  writer should also treat the status file's `phase: syncing`/`conflict`
  as the reverse signal — "gitloop is mid-write, don't start one of your
  own".

## Error isolation

Each repository runs in its own goroutine (`Daemon.superviseRepo`). A panic
anywhere in that repository's loop (including the git client factory call)
is recovered in `Daemon.runRepoGuarded` and converted to an error, which
triggers an exponential backoff retry (30s initial, doubling, capped at
10 minutes) rather than crashing the process or affecting other
repositories. The repository's file watch is retried on the same schedule but
separately (see "File watching"). `context` cancellation (SIGTERM/SIGINT via
`signal.NotifyContext` in `cmd/gitloop/run.go`) propagates to every
goroutine for a graceful shutdown, checked ahead of the retry path so a
canceled context never triggers a spurious backoff sleep.

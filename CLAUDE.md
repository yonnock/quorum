# CLAUDE.md

Guidance for coding agents working in this repository.

## What this is

One Go binary that reviews pull requests with a panel of reviewers on Codex,
Claude Code or Grok (`quorum review`), drives a PR to green through review-fix
rounds (`quorum babysit`), and does either of those unattended from a launchd
agent (`quorum`, `quorum install`).

It is a port of three separate tools: `pr-codex-review` 1.6.0, `babysit` 0.6.2
(both Bash) and `prbot` 0.5.1 (Go). The safety stops that carried over are the
constraints listed below, and each has a test. [docs/parity.md](docs/parity.md)
is the migration ledger from that port: outdated, kept for reference only.

User-facing documentation is [README.md](README.md) and
[docs/reference.md](docs/reference.md).

## Layout

```text
main.go              the entry point: var Version, and one call into internal/cli

internal/cli/        the command line
  app.go             the app struct, command dispatch, tool resolution, PATH widening
  flags.go           the argument parser (options and positionals may interleave)
  repo.go            resolving a PR argument and the repository it belongs to
  review_cmd.go      `quorum review` + its terminal reporter
  babysit_cmd.go     `quorum babysit` + its terminal reporter
  poll.go            the agent's poll cycle, and orphan recovery
  status.go          the dashboard, and the merge-state tracker `watch` runs
  run.go             run, logs, watch
  gc.go              the cache collector and everything that measures the cache
  end_cache.go       the on-disk cache of the dashboard's last known GitHub states
  automerge.go       the queue-position suffix of an auto-merge result
  notify.go          action notices, with a terminal fallback
  doctor.go setup.go configui.go agent.go

internal/review/     the reviewer panel: worktree, fan-out, aggregation, findings
internal/loop/       the review-fix pipeline: CI, fix sessions, gates
internal/deps/       shared dependency trees, keyed by lock file hash
internal/cachefs/    removing cache entries, read-only trees included
internal/target/     resolving a manual run's target: a pull request or a pushed branch
internal/engine/     seam between the pipeline and the CLIs: Reviewer/Fixer and their
                     constructors
  spec/              the engine table: names, binaries, efforts, review defaults;
                     the Model and Bins values
internal/codex/      codex exec wrapper, flag construction, session recovery
internal/claudecli/  Claude Code CLI adapter
internal/grokcli/    Grok CLI adapter
internal/headless/   what the Claude Code and Grok adapters share
internal/usagelimit/ the engines' usage-limit error and its reset time
internal/proc/       run with a timeout, kill the whole process group; run claims,
                     file and directory locks
internal/envexec/    run a command inside the worktree, through direnv
internal/runtmp/     a private TMPDIR per run, removed on every exit
internal/rundir/     a run directory: name, layout, live claim, age sweep, isolated
                     environment, the .envrc refusal
internal/gh/         the GitHub CLI, with one retry policy
internal/git/        git, always against an explicit directory
internal/config/ internal/state/ internal/paths/ internal/ui/ internal/logbook/
internal/runner/     what the agent does per pull request, Tools and the option builders
internal/automerge/  approving and merging one reviewed head
internal/history/    the log of finished runs, written beside the state file
internal/notify/     macOS notifications through terminal-notifier
internal/prkey/      the owner/repo#number key every store uses, and the repository slug
                     run directories and the dependency cache are named by
internal/firstline/  the one line of command output an error message quotes
internal/atomicfile/ replacing small files in one rename
internal/agentstate/ markers of runs in flight, the usage-limit pause, the poll
                     heartbeat, load average
```

The dependency direction is one way: `cli` uses everything except `engine`,
`runner` uses `loop`, `review` and `automerge`, `loop` uses `review`, and
`review` and `loop` are the only users of `engine` (which builds
codex/claudecli/grokcli); everything else reaches the engine table and the
`Model`/`Bins` values through the leaf `engine/spec`. `review` also uses `deps`,
`envexec`, `gh`, `git`, `rundir` and `target`. Keep it that way; a cycle here
usually means a piece of policy ended up in the wrong layer.

`Version` lives in `main.go` rather than in `internal/cli` and is passed to
`cli.Run`. Both the Homebrew formula (`-ldflags "-X main.Version=..."`) and the
release job in `ci.yml` (which greps the literal `var Version = "X.Y.Z"` line
out of `main.go`) depend on that. Moving it breaks release and version
reporting without breaking the build.

## Constraints

- **Safety stops are deliberate.** Refusing to post on head drift, refusing to
  report ready after the base moved beyond the reviewed head, refusing
  automatic `direnv allow` on an `.envrc` the PR changed, refusing a fenced or
  structurally wrong aggregator answer, refusing dirty or diverged checkouts and
  fork PRs, stopping a fix round that produced nothing. Do not weaken one to
  make a run pass. Each has a test. The one recorded tolerance: tracked files
  the environment prewarm rewrote before any reviewer ran (devbox regenerating
  its lock) pass the review cleanliness gates with exactly that content;
  anything else still fails.
- **The five-section contract is load-bearing.** `findings.json` is produced by
  counting bullets under `## Blockers`, `## Critical`, `## Suggestions` and
  `## Questions`. A renamed heading or a finding written as prose counts as
  zero, which turns a PR with real blockers into a clean one. That is why
  `validateComment` fails the run instead of posting.
- **Only Blockers and Critical keep the loop alive.** Suggestions and Questions
  go to each fix round once. Making either of them blocking prevents
  convergence. The one terminal exception: after a clean final review,
  `FIX_SUGGESTIONS` runs a single triage round over the leftover Suggestions,
  once per run; it must never re-enter the loop. Commits it pushes disqualify
  the head from auto-merge until a review has seen them. Only a run that is
  going to merge pays for that review (`VerifySuggestionRound`); it gates and
  nothing else: a Blocker or Critical in it ends the run with
  `ErrNotConverged` instead of starting a fix round.
- **A run never ends on a follow-up review alone.** Rounds after the first
  review only the commits since the last review (`internal/loop/scope.go`). A
  clean one is followed by a review of the whole change, unless the whole change
  was already found clean or read twice. A base merge, a rewritten head or a git
  error always leads to a review of the whole change. `wholeReviewLimit` is what
  lets a large change converge: each full panel finds something new in code the
  last one had read.
- **Exit code 75 of the test command is accepted only between rounds.** It says
  that the checks passed against a base that has moved since. The gate before a
  push must pass on the current base.
- **Fix sessions run with the sandbox bypassed** (`--sandboxed` opts out). They
  push and run tests unattended, which a sandboxed `codex exec` would silently
  skip. Reviews never get the bypass and run read-only.
- **The pipeline posts fix-log comments, never Codex.** The session writes the
  text under a `PR COMMENT:` marker; the pipeline posts it via `gh`. No comment
  may mention AI or automation.
- **Session recovery matches on the worktree path**, which is unique per run.
  That uniqueness is the entire reason resuming cannot hijack a concurrent Codex
  session started elsewhere. If you change the run directory layout, keep it.
- **Commands run in their own process group** so a timeout reaches every
  descendant. Codex spawns MCP servers and toolchains below itself. Do not
  replace `internal/proc` with a plain `exec.CommandContext`; its kill only
  reaches the direct child.
- **The dashboard may only read small files.** `watch` rebuilds it every second
  (`watchInterval`) and paints only a frame that changed, so what it reads per
  frame has to stay cheap; its one subprocess, `launchctl list` for the agent's
  state, runs at most every 30 seconds (`agentTTL`). Fix loops report themselves
  through `progress.json`, which is rewritten whole on every phase change;
  reviewers report through `output/events.log`. Neither the Codex logs nor the
  run's message files are ever parsed for progress: `fix-round-1.log` passes a
  megabyte within minutes. GitHub is asked outside the frame as well: `watch`
  polls merge states in a goroutine beside the redraw, and `status` asks once
  before it draws. A network call inside `dashboard` would make the screen wait
  on it every second.
- **`gh pr checks` is not trustworthy right after a push.** It briefly still
  answers for the previous head, so a red commit reads as green. Never read a
  check result before GitHub reports the pushed sha as the PR head. Even then
  its list may still lack Actions runs GitHub has not registered yet, so a
  green answer is only accepted after `confirmCI` checks the exact head sha:
  required checks reported and passed, Actions runs finished.
- **A head that conflicts with its base gets no CI.** GitHub starts no
  `pull_request` workflow for it, so its required checks never report. That is
  why `ensureCIGreen` runs the base update after every pushed CI fix, and why
  `confirmCI` asks GitHub for a conflict before it blames a missing check. Only
  `ensureFinalCIGreen`, the wait after the suggestion round, skips the update:
  no review follows it, and a base merge is never reported ready unreviewed.
  The local conflict probe (`git.MergeConflicts`) reads a full
  `git merge-tree`; do not switch it back to `--quiet`, which git 2.54 answers
  with exit 0 for merges that conflict.
- **A review run directory belongs to its review only while the review runs.**
  Its claim ends when `review.Runner.Run` returns, and cache collection may
  remove the directory from then on. Anything the pipeline needs later, such as
  the comment the offline loop posts after its push, comes from the returned
  `review.Result`, never from a path into that directory.
- **Help text, option parsing and `docs/reference.md` describe the same flags.**
  When you touch one, update all three; `internal/cli/flags_doc_test.go` fails
  when they disagree. The README shows only the flags worth an example; the full
  table lives in the reference.

## Local development

Run the working tree directly while changing code:

```bash
go run . [command] [args...]
```

To make the current checkout the `quorum` used by the shell, rebuild the local
binary:

```bash
go build -o ~/.local/bin/quorum .
```

On the maintainer's machine, `~/.local/bin` precedes `/opt/homebrew/bin`, so
this local build wins over the Homebrew installation. `which quorum` should
print `/Users/yonnock/.local/bin/quorum`; the Homebrew binary remains available
at `/opt/homebrew/bin/quorum`.

## Checks before committing

Install trusted copies of the tracked Git hooks once per clone and after a hook
changes:

```bash
make install-hooks
```

Run the shared format, race-test, build, dead-code and lint checks with:

```bash
make check
go run . --help && go run . review --help && go run . babysit --help
```

The project-local Claude Code Stop hook runs `make check` after a session
changes Go or check configuration. Its state lives under `.git` and must not
be moved into the working tree.

## Test data

Test fixtures must be fictional. Never copy real usernames, organisations,
repositories, branches, pull request numbers, titles, URLs, IDs or payloads
into tests. Use obvious placeholders such as `acme/api`, `example-user` and PR
`42`. Go module import paths are code references, not fixtures.

## Testing what has no test

The end-to-end path spends real Codex tokens, so it is not in CI. When you
change `internal/review` or `internal/loop`, run this against a PR you do not
mind, in order:

1. `quorum review <pr> --dry-run -n 2` for the reviewer fan-out, the dependency
   cache, aggregation and validation, without posting.
2. `quorum review <pr> -n 2` for posting and `findings.json`.
3. `quorum babysit <pr> --max-iter 1` for the fix session, session recovery, the
   push barrier and the fix-log comment.

## Releases

Distribution is the Homebrew tap `yonnock/homebrew-tap`. The formula there is
updated automatically; never edit it by hand for a version bump.

Releasing is one edit: set `Version` in `main.go` and merge it to `main`. Do not
tag by hand. The `release` job in `ci.yml` reads that constant and creates the
tag and release only when the current commit changed it from its first parent
and no `vX.Y.Z` release exists yet. A merge that leaves `Version` alone releases
nothing, so ordinary changes cannot retry a failed release from the wrong
commit; rerun the version-changing workflow instead.

Patch for bugfixes, minor for anything that adds or changes a flag.

The formula bump then runs as the last step of that release job, which is
deliberate and easy to get wrong if you touch it: GitHub does not start a
workflow from an event raised with the default `GITHUB_TOKEN`, so a release the
CI cut for itself never arrives as a `release: published` event. Releases
published by hand still enter through `update-homebrew-tap.yml`. Both paths use
the same action and the same non-cancelling concurrency queue, so release
creation and the formula push are one critical section. The action's formula
push is also an optimistic compare-and-swap: it fetches the current tap branch,
refuses to replace a newer formula tag with an older one, and retries from the
new head when another release pushes first.

If its version is still the newest, rerunning the version-changing workflow
carries an existing tag through to the formula step, so a failed update can be
retried without creating the release again. The retry first verifies that the
existing tag resolves to the same commit; it fails rather than updating the
formula from a same-version release elsewhere. The same check runs before
release creation when a tag exists without a release, because GitHub would
otherwise ignore `--target` and publish from that tag.

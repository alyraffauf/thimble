# How reviews work

When a matching pull request event or `@mention` arrives from Jetstream v2 (or when you run `thimble review` manually), `thimble` runs a self-contained review pipeline in Go without invoking an external agent CLI.

## Workspaces and Git mirrors

For each repository it reviews, `thimble` keeps a bare Git mirror under `daemon.workspaces_dir` (defaulting to `$CACHE_DIRECTORY/workspaces` or `$XDG_CACHE_HOME/thimble/workspaces`).

When a review starts, `thimble` updates the mirror, checks out the pull request into an isolated worktree, runs the review, and removes the worktree when the review finishes.

Periodic background maintenance keeps disk usage bounded:

- Removes orphaned worktrees older than `daemon.worktree_ttl` (default `24h`).
- Evicts idle bare mirrors older than `daemon.mirror_ttl` (default `336h`).
- Enforces an LRU disk cap across mirrors via `daemon.max_workspace_mb` (default `2048` MiB).

Because `daemon.workspaces_dir` holds only rebuildable Git caches, you can wipe it at any time without losing review state.

## Agent tools and diff links

The built-in Go agent loop talks directly to your configured LLM API and inspects the pull request through two sets of tools. It has no shell execution tool.

### Read-only workspace tools

All local tools are jailed to the pull request's temporary worktree:

- `read_file`
- `list_files`
- `search_files` (uses `rg` respecting `.gitignore` when installed, and falls back to a built-in Go walker)
- `git_diff`
- `git_log`
- `git_show`

### In-process Tangled tools

The agent can read surrounding context from Tangled and post the final review comment:

- Pull requests: `view_pull_request`, `diff_pull_request`, and target-scoped `comment_on_pull_request`
- Issues and repositories: `list_issues`, `view_issue`, `view_repo`
- Spindle CI pipelines: `list_pipelines`, `view_pipeline`, `pipeline_status`, `pipeline_logs`

When reviewing a patch round, `thimble` passes the pull request's Tangled diff URL to the agent so findings link directly to the relevant diff lines, for example ``[`path/file.go:24`](https://tangled.org/owner/repo/pulls/<rkey>/<round>#file-path/file.go:R24)``.

Every review comment starts with a blockquote header showing the model, reasoning effort (when set), and short commit SHA, and ends with one of four verdicts: `Mergeable as-is`, `Mergeable with fixes`, `Needs changes`, or `Do not merge`.

When `triggers.placeholder_comment` is enabled (the default) and the active auth session can call `com.atproto.repo.putRecord`, `thimble` posts an in-progress placeholder comment once a job passes its skip checks, then edits that comment in place with the finished review or walkthrough (or a short failure notice if the run does not complete). Each review run posts its own comment and leaves earlier review comments untouched.

## Static analysis

Before each full review, `thimble` runs a fixed set of static analyzers on the files the pull request changed and includes their findings in the agent prompt. The agent treats those findings as leads to verify and cites the tool and rule for any finding it keeps.

Repositories cannot add, remove, or configure analyzers. `thimble` selects them strictly by file type:

| Analyzer         | Files                               | Looks for                                    |
| ---------------- | ----------------------------------- | -------------------------------------------- |
| gitleaks         | all                                 | committed secrets (matches are redacted)     |
| shellcheck       | `*.sh`, `*.bash`, `*.ksh`, `*.bats` | shell bugs (style-level notes are dropped)   |
| actionlint       | `.github/workflows/*.yml`           | workflow errors and script injection         |
| ruff             | `*.py`, `*.pyi`                     | pyflakes errors and bugbear (`E4,E7,E9,F,B`) |
| biome            | JS and TS                           | correctness, suspicious, and security rules  |
| deadnix          | `*.nix`                             | unused bindings                              |
| syntax           | Go, JSON, TOML, YAML                | new syntax errors (built-in)                 |
| conflict-markers | all text                            | leftover merge conflict markers (built-in)   |

### Filtering and isolation

- **Changed lines only.** Only findings on lines the pull request added or changed reach the agent prompt, up to 50 findings per analyzer. Findings on unchanged lines are counted instead. Built-in syntax checks apply to the whole changed file.
- **No repository code execution.** Every analyzer parses code without running it, and each runs with `thimble`'s own configuration rather than any config file from the repository so a pull request cannot silence checks.
- **Linux Landlock sandbox.** External analyzers receive only a scratch copy of the changed files and run inside a Linux [Landlock](https://docs.kernel.org/userspace-api/landlock.html) sandbox. They cannot read the worktree, `.git`, or `daemon.data_dir` (where OAuth tokens live), cannot open TCP connections, and run with CPU and file-size limits.
- **Graceful fallback.** If the kernel or seccomp policy blocks Landlock, `thimble` skips external analyzers and reports them as not run. A missing, failing, or timed-out analyzer never blocks a review. The prompt tells the agent which analyzers did not run.

To disable static analysis, set `checks.enabled = false` in `config.toml`. To change the stage's total time budget from the `3m` default, set `checks.timeout`.

## Persistent state and session resumption

SQLite state and pending ATProto write attestations live separately from Git caches in `daemon.data_dir` (defaulting to `$STATE_DIRECTORY` or `$XDG_DATA_HOME/thimble`).

The database stores:

- Jetstream v2 cursors so the daemon resumes where it left off after restarts.
- Deduplicated event claims so the same pull request event is not reviewed twice.
- Repository metadata and per-PR pause state.
- Pull request session records and full agent conversation histories.

When `agent.resume_sessions` is `true` (the default), follow-up `@mentions` and new patch rounds continue the stored conversation cleanly across restarts. Pending ATProto write attestations are replayed automatically on startup, or manually with `thimble auth attestations retry`.

## Runtime dependencies

At runtime, `thimble` requires only the `thimble` binary and `git`. Installing `ripgrep` (`rg`) and the external static analyzers (`gitleaks`, `shellcheck`, `actionlint`, `ruff`, `biome`, `deadnix`) enables faster search and static analysis. Both the Nix package and the published OCI container image bundle all of them.

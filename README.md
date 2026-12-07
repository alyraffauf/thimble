# thimble

`thimble` is a pull request review daemon for [Tangled](https://tangled.org). It watches Tangled pull request events on Jetstream v2, checks out each PR into a local read-only worktree, runs a built-in review agent against it, and posts review comments back to Tangled.

## Installation

### With Nix

```bash
nix profile add github:alyraffauf/thimble
```

### From source

```bash
go install github.com/alyraffauf/thimble/cmd/thimble@latest
```

## Quick start

```bash
# Write a starter config to $XDG_CONFIG_HOME/thimble/config.toml
thimble config init

# Log in to Tangled with OAuth (or set THIMBLE_ACCOUNT + THIMBLE_APP_PASSWORD for headless use)
thimble auth login bot.example.com

# Configure an LLM backend: either an API key or ChatGPT Codex OAuth
thimble auth codex login
# Or: export ANTHROPIC_API_KEY="sk-ant-..."

# Check your config and resolve configured bot DIDs
thimble config validate

# Start watching Jetstream v2 (edit config.toml or pass --provider codex)
thimble daemon --provider codex

# Or run a single review on demand
thimble review --provider codex did:plc:repo1234567890abcdefghi 3lf4abcd12345
```

Edit `config.toml` to choose what to review and which model backend to run (every scope and mention list takes DIDs: account DIDs for owners, authors, and mention accounts, and repo DIDs for `repos`; handles and owner/name references are rejected):

```toml
[scope]
owners = ["did:plc:alice1234567890abcdefg"]
repos = ["did:plc:repo1234567890abcdefghi"] # repo DIDs, not owner/name

[mentions]
enabled = true
accounts = ["did:plc:bot1234567890abcdefghij"]
scope = "configured"
allowed_callers = "collaborators"

[agent]
provider = "codex" # anthropic | openai | openrouter | codex
model = "gpt-6.2-sol"
reasoning_effort = "medium"
max_turns = 24
max_tokens = 8192
resume_sessions = true
```

## Authentication

Credentials and API keys stay out of `config.toml`.

### Tangled account

For interactive use, run `thimble auth login <handle>`. OAuth tokens go into the OS keyring by default, or into `<data_dir>/auth/credentials.json` with `--insecure`. Use `thimble auth status`, `list`, `switch`, `token`, and `logout` to manage stored accounts, or pass `--account <handle|did>` (or `THIMBLE_ACCOUNT`) to pick one per invocation.

For headless services and containers, set `THIMBLE_ACCOUNT` to a handle or DID along with either `THIMBLE_APP_PASSWORD` or `THIMBLE_APP_PASSWORD_FILE`. `THIMBLE_APP_PASSWORD_FILE` reads a secret file from disk, which fits systemd `LoadCredential`, Docker secrets, agenix, or sops-nix.

### Model providers

Choose a provider in `[agent]` (or with `--provider`):

- `codex`: uses ChatGPT Codex OAuth against the Codex Responses API (`gpt-6.2-sol` by default). Run `thimble auth codex login` to authenticate via PKCE (pass `--no-browser` on remote/headless machines to paste the callback URL, and `--insecure` when no OS keyring is available). Check or clear stored tokens with `thimble auth codex status` and `thimble auth codex logout`. For containers and servers, set `THIMBLE_CODEX_AUTH_FILE` to a mounted JSON file (either thimble's `codex.json` or Codex CLI's `auth.json`). If no thimble-managed token is stored, `thimble` falls back read-only to `$CODEX_HOME/auth.json` or `~/.codex/auth.json`.
- `anthropic`: set `ANTHROPIC_API_KEY` or `ANTHROPIC_API_KEY_FILE`.
- `openai`: set `OPENAI_API_KEY` or `OPENAI_API_KEY_FILE` (optional when `agent.base_url` points to a local OpenAI-compatible server such as Ollama or vLLM; also works with Gemini's OpenAI-compatible endpoint).
- `openrouter`: set `OPENROUTER_API_KEY` or `OPENROUTER_API_KEY_FILE`.

## How reviews run

For each matching PR or `@mention`, `thimble` updates a bare git mirror under `daemon.workspaces_dir` (defaulting to `$CACHE_DIRECTORY/workspaces` or `$XDG_CACHE_HOME/thimble/workspaces`), checks out the PR into a worktree, runs its built-in Go agent loop directly against the configured LLM API, and removes the worktree once the review finishes. Periodic maintenance prunes orphaned worktrees, evicts idle bare mirrors (`daemon.mirror_ttl`), and enforces an LRU disk cap (`daemon.max_workspace_mb`). The agent gets read-only workspace tools jailed to the worktree (`read_file`, `list_files`, `search_files`, `git_diff`, `git_log`, `git_show`) with no shell execution, plus in-process Tangled tools (`view_pull_request`, `diff_pull_request`, `list_issues`, `view_issue`, `view_repo`, `list_pipelines`, `view_pipeline`, `pipeline_status`, `pipeline_logs`, and target-scoped `comment_on_pull_request`). `search_files` uses `rg` (ripgrep, respecting `.gitignore`) when available and falls back to a built-in Go walker. When reviewing a patch round, the agent also receives the PR's Tangled diff URL so it can link findings directly to diff lines (for example ``[`path/file.go:24`](<https://tangled.org/owner/repo/pulls/<rkey>/<round>#file-path/file.go:R24>)``). Only `thimble`, `git`, and optionally `rg` and the static analyzers below (all bundled in the Nix package and OCI image) are needed at runtime.

SQLite state (Jetstream cursors, deduplicated events, repo metadata, PR session records, and agent conversation histories) and pending ATProto write attestations live separately in `daemon.data_dir` (defaulting to `$STATE_DIRECTORY` or `$XDG_DATA_HOME/thimble`). Follow-up `@mentions` and new patch rounds resume the stored conversation cleanly across restarts, and pending write attestations retry on startup or via `thimble auth attestations retry`.

### Static analysis

Before each full review, `thimble` runs a fixed set of static analyzers on the files the PR changed and puts their findings in the agent's prompt. The agent treats them as leads to verify and cites the tool and rule for any it keeps. Repositories cannot add, remove, or configure analyzers; `thimble` picks them by file type:

| Analyzer   | Files                               | Looks for                                          |
| ---------- | ----------------------------------- | -------------------------------------------------- |
| gitleaks   | all                                 | committed secrets (matches are redacted)           |
| shellcheck | `*.sh`, `*.bash`, `*.ksh`, `*.bats` | shell bugs (style-level notes are dropped)         |
| actionlint | `.github/workflows/*.yml`           | workflow errors and script injection               |
| ruff       | `*.py`, `*.pyi`                     | pyflakes errors and bugbear (`E4,E7,E9,F,B`)       |
| biome      | JS and TS                           | correctness, suspicious, and security rules        |
| deadnix    | `*.nix`                             | unused bindings                                    |
| built-in   | Go, JSON, TOML, YAML; all text      | new syntax errors; leftover merge conflict markers |

Only findings on lines the PR added or changed reach the prompt; the rest are counted. None of the analyzers execute repository code, and each runs with `thimble`'s own configuration rather than any config file in the repository, so a PR cannot silence them. External analyzers see only a scratch copy of the changed files and run inside a Linux [Landlock](https://docs.kernel.org/userspace-api/landlock.html) sandbox: they cannot read the worktree, `.git`, or `daemon.data_dir` (where OAuth tokens live), cannot open TCP connections, and get CPU and file-size limits. If the kernel or seccomp policy does not allow Landlock, external analyzers are skipped and reported as not run. A missing, failing, or timed-out analyzer never blocks the review; the prompt says which ones did not run. Set `checks.enabled = false` to turn the stage off, or `checks.timeout` to change its time budget (default `3m`).

## Observability and health checks

Enable the optional HTTP listener with `daemon.health_addr` (for example `127.0.0.1:8080`, `THIMBLE_DAEMON_HEALTH_ADDR`, or `--health-addr`):

- `GET /healthz`: liveness probe (`200 OK` while the daemon process is up).
- `GET /readyz`: readiness probe (`200 OK` when watching Jetstream v2, `503 Service Unavailable` during startup, stream errors, or shutdown draining).
- `GET /metrics`: Prometheus exposition format reporting LLM token consumption (`thimble_llm_tokens_total{provider,model,type}`), LLM request counts and latency, agent tool calls, review outcomes/durations/turns, posted comments, Jetstream batches/events/cursor/lag, queue depth, workspace pruning/reclaimed bytes, SQLite retention, and Go/process runtime stats.

Static analysis has its own metrics:

- `thimble_static_analyzer_duration_seconds{tool}`, `thimble_static_analyzer_runs_total{tool,status}`, and `thimble_static_analyzer_findings_total{tool,lines}` report how long each analyzer took, whether it ran, and how many findings fell on changed or unchanged lines.
- `thimble_static_analyzer_findings_cited_total{tool}` counts findings shown to the agent that a posted review finding overlaps: same file, line ranges within two lines of each other. Divide it by the `lines="changed"` findings to get the share the agent used.
- `thimble_review_findings_total{overlaps_analyzer}` splits the line-anchored findings of posted full reviews by whether they overlap an analyzer finding. It counts only reviews where analysis ran.

Overlap is a proxy: it shows the agent repeated a location, not that the finding is correct.

Run `thimble healthcheck` (or `thimble healthcheck --ready`) to probe a running daemon without installing `curl` or `wget`.

On `SIGTERM`, the daemon immediately stops reading new Jetstream events, flips `/readyz` to `503`, and gives in-flight reviews up to `daemon.shutdown_timeout` (default `45s`) to finish before cancelling them.

## Deployment

### Docker / OCI (Nix layered image)

Build and load the layered OCI image directly with Nix:

```bash
# Stream straight into Docker/Podman without writing a tarball to disk
nix run .#ociImageStream | docker load

# Or build the OCI tarball into ./result
nix build .#ociImage && docker load < result
```

Then start it with [compose.yaml](compose.yaml) (or your container orchestrator). The image separates persistent state (`/var/lib/thimble`) from rebuildable git cache (`/var/cache/thimble`), runs as non-root `thimble` (`1000:1000`), logs JSON, supports comma-separated list env vars (such as `THIMBLE_SCOPE_OWNERS="did:plc:alice1234567890abcdefg,did:plc:bob1234567890abcdefghij"`) and `*_FILE` secret mounts, and configures a built-in `Healthcheck` running `/bin/thimble healthcheck`.

### NixOS service

Import the flake module `thimble.nixosModules.default` and enable `services.thimble`:

```nix
{
  services.thimble = {
    enable = true;
    account = "bot.example.com";
    appPasswordFile = "/run/secrets/tangled-app-password";
    anthropicApiKeyFile = "/run/secrets/anthropic-api-key";
    settings = {
      daemon = {
        health_addr = "127.0.0.1:8080";
        log_format = "json";
      };
      scope.owners = ["did:plc:alice1234567890abcdefg"];
      mentions.accounts = ["did:plc:bot1234567890abcdefghij"];
      agent.provider = "anthropic";
    };
  };
}
```

The module stores persistent state in systemd `StateDirectory` (`/var/lib/thimble`), keeps rebuildable git mirrors in `CacheDirectory` (`/var/cache/thimble/workspaces`), and injects secret files via `LoadCredential`.

## Configuration

`thimble` reads settings from flags, `THIMBLE_*` environment variables, and `config.toml`, in that precedence order.

- `thimble config init` writes a commented starter file.
- `thimble config validate` checks settings and resolves handles and repositories.
- `thimble config show` prints the effective config with secrets redacted.
- `thimble <command> --help` lists all flags and subcommands.

## Development

```bash
nix develop
just test
nix fmt
nix flake check
```

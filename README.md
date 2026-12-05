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

# Check your config and resolve configured handles and repos
thimble config validate

# Start watching Jetstream v2 (edit config.toml or pass --provider codex)
thimble daemon --provider codex

# Or run a single review on demand
thimble review --provider codex alice.example.com/my-repo 3lf4abcd12345
```

Edit `config.toml` to choose what to review and which model backend to run:

```toml
[scope]
owners = ["alice.example.com"]
repos = ["bob.example.com/some-repo"]

[mentions]
enabled = true
accounts = ["bot.example.com"]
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
- `anthropic`: set `ANTHROPIC_API_KEY`.
- `openai`: set `OPENAI_API_KEY` (optional when `agent.base_url` points to a local OpenAI-compatible server such as Ollama or vLLM; also works with Gemini's OpenAI-compatible endpoint).
- `openrouter`: set `OPENROUTER_API_KEY`.

## How reviews run

For each matching PR or `@mention`, `thimble` updates a bare git mirror under `daemon.data_dir`, checks out the PR into a worktree, and runs its built-in Go agent loop directly against the configured LLM API. The agent gets read-only workspace tools jailed to the worktree (`read_file`, `list_files`, `search_files`, `git_diff`, `git_log`, `git_show`) with no shell execution, plus in-process Tangled tools (`view_pull_request`, `diff_pull_request`, `list_issues`, `view_issue`, `view_repo`, `list_pipelines`, `view_pipeline`, `pipeline_status`, `pipeline_logs`, and target-scoped `comment_on_pull_request`). `search_files` uses `rg` (ripgrep, respecting `.gitignore`) when available and falls back to a built-in Go walker. When reviewing a patch round, the agent also receives the PR's Tangled diff URL so it can link findings directly to diff lines (for example ``[`path/file.go:24`](<https://tangled.org/owner/repo/pulls/<rkey>/<round>#file-path/file.go:R24>)``). Only `thimble`, `git`, and optionally `rg` (bundled in the Nix package) are needed at runtime, so it fits in a minimal container image.

SQLite state (Jetstream cursors, deduplicated events, repo metadata, PR session records, and agent conversation histories) lives in `daemon.data_dir`. Follow-up `@mentions` and new patch rounds resume the stored conversation cleanly across restarts. Pending ATProto write attestations queue under `<data_dir>/attestations` and retry on startup or via `thimble auth attestations retry`.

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

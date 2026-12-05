# thimble

`thimble` is a pull request review daemon for [Tangled](https://tangled.org). It watches Tangled pull request events on Jetstream v2, checks out each PR into a local read-only worktree, runs an Agent Client Protocol (ACP) coding agent against it, and posts review comments back to Tangled.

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

# Log in with OAuth (or pass an app password for headless use)
thimble auth login bot.example.com

# Check your config and resolve configured handles and repos
thimble config validate

# Start watching Jetstream v2
thimble daemon

# Or run a single review on demand
thimble review alice.example.com/my-repo 3lf4abcd12345
```

Edit `config.toml` to choose what to review and which ACP agent to run:

```toml
[scope]
owners = ["alice.example.com"]
repos = ["bob.example.com/some-repo"]

[mentions]
enabled = true
accounts = ["bot.example.com"]
scope = "configured"
allowed_callers = "collaborators"

[acp]
command = "codex-acp"
permission_policy = "read-only"
resume_sessions = true
```

## Authentication

Account credentials stay out of `config.toml`.

For interactive use, run `thimble auth login <handle>`. OAuth tokens go into the OS keyring by default, or into `<data_dir>/auth/credentials.json` with `--insecure`. Use `thimble auth status`, `list`, `switch`, `token`, and `logout` to manage stored accounts, or pass `--account <handle|did>` (or `THIMBLE_ACCOUNT`) to pick one per invocation.

For headless services such as systemd or CI, set `THIMBLE_ACCOUNT` to a handle or DID along with either `THIMBLE_APP_PASSWORD` or `THIMBLE_APP_PASSWORD_FILE`. `THIMBLE_APP_PASSWORD_FILE` reads a secret file from disk, which fits systemd `LoadCredential`, agenix, or sops-nix.

## How reviews run

For each matching PR or `@mention`, `thimble` updates a bare git mirror under `daemon.data_dir`, checks out the PR into a worktree, and starts the configured ACP agent with read-only permissions. It attaches its own built-in MCP server (`thimble mcp`) over stdio, which exposes read-only Tangled inspection tools and a target-scoped `comment_on_pull_request` tool. `thimble` strips credential environment variables from the ACP agent subprocess and forwards them only to `thimble mcp`.

SQLite state (Jetstream cursors, deduplicated events, repo metadata, and ACP session IDs) lives in `daemon.data_dir`. Pending ATProto write attestations queue under `<data_dir>/attestations` and retry on startup or via `thimble auth attestations retry`.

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

# thimble

`thimble` watches [Tangled](https://tangled.org) pull requests on Jetstream v2, checks out each pull request into a local read-only worktree, runs sandboxed static analysis and a built-in review agent against the diff, and posts a structured review comment back to Tangled.

It runs as a single Go binary with no external agent CLI. Every review includes a summary, line-linked findings against the Tangled diff view, a verdict (`Mergeable as-is`, `Mergeable with fixes`, `Needs changes`, or `Do not merge`), and provenance showing the model and commit reviewed. Follow-up mentions and new patch rounds resume the same conversation across restarts.

## What thimble does

- **Reviews pull requests automatically or on demand.** Watch specific repository owners, repository DIDs, or pull request authors on Jetstream v2, or run `thimble review` on one pull request from the terminal.
- **Runs static analyzers before the model reads the diff.** Before each full review, `thimble` runs `gitleaks`, `shellcheck`, `actionlint`, `ruff`, `biome`, `deadnix`, and built-in syntax and merge-conflict checks on changed files inside a Linux Landlock sandbox. Only findings on lines the pull request touched reach the agent prompt.
- **Reads the codebase without shell access.** The review agent inspects the worktree through read-only file and Git tools plus in-process Tangled tools for pull requests, issues, repositories, and Spindle CI logs.
- **Honors repository guidance safely.** `thimble` loads `.thimble.toml`, `AGENTS.md`, and `CLAUDE.md` from the target branch commit rather than the pull request head, so an incoming branch cannot weaken its own review rules.
- **Works with four model backends.** Use Anthropic, OpenAI (or any OpenAI-compatible server such as Ollama or vLLM), OpenRouter, or ChatGPT Codex OAuth.

## Install

Install with Nix (includes `git`, `ripgrep`, and every external static analyzer on `PATH`):

```bash
nix profile add github:alyraffauf/thimble
```

Or install from source with Go:

```bash
go install github.com/alyraffauf/thimble/cmd/thimble@latest
```

Pull the prebuilt OCI image from GitHub Container Registry at `ghcr.io/alyraffauf/thimble`:

```bash
docker pull ghcr.io/alyraffauf/thimble:latest
```

GitHub Actions publishes `ghcr.io/alyraffauf/thimble:latest` on every push to `main` and commit-pinned images at `ghcr.io/alyraffauf/thimble:sha-<git-sha>`. See [Deployment](docs/deployment.md) for Docker Compose, Podman, and local Nix OCI builds.

## Quick start

1. Create a starter config file at `$XDG_CONFIG_HOME/thimble/config.toml`:

   ```bash
   thimble config init
   ```

2. Sign in to the Tangled account that will post reviews:

   ```bash
   thimble auth login bot.example.com
   ```

   For headless servers and containers, set `THIMBLE_ACCOUNT` and `THIMBLE_APP_PASSWORD` or `THIMBLE_APP_PASSWORD_FILE` instead. See [Authentication](docs/authentication.md).

3. Configure a model provider. Either log in with ChatGPT Codex OAuth or export an API key:

   ```bash
   thimble auth codex login
   ```

   ```bash
   export ANTHROPIC_API_KEY="sk-ant-..."
   ```

4. Edit `config.toml` to choose which accounts, repositories, and bot mentions `thimble` should watch. Every list in `[scope]` and `[mentions]` takes immutable ATProto DIDs rather than handles or `owner/name` strings:

   ```toml
   [scope]
   owners = ["did:plc:alice1234567890abcdefg"]
   repos = ["did:plc:repo1234567890abcdefghi"]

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

5. Validate the configuration and resolve configured bot DIDs:

   ```bash
   thimble config validate
   ```

6. Run a single review on demand, or start the daemon to watch Jetstream v2:

   ```bash
   # One-off review
   thimble review --provider codex did:plc:repo1234567890abcdefghi 3lf4abcd12345

   # Continuous daemon
   thimble daemon --provider codex
   ```

## Pull request commands

When `[mentions]` is enabled, collaborators (or whoever `mentions.allowed_callers` permits) can direct the bot on a pull request by putting a command on its own line in a comment or pull request body:

| Command                        | Effect                                                                     |
| ------------------------------ | -------------------------------------------------------------------------- |
| `@bot.example.com review`      | Run a full review on the current patch. Also accepts `rereview` or `full`. |
| `@bot.example.com walkthrough` | Post a walkthrough of the changes without a full findings review.          |
| `@bot.example.com pause`       | Pause automatic reviews on this pull request.                              |
| `@bot.example.com resume`      | Re-enable automatic reviews on this pull request.                          |

An optional leading slash (such as `@bot.example.com /review`) works too. `thimble` ignores commands inside code blocks, quotes, lists, and prose paragraphs. See [Repository setup](docs/repository-setup.md) for per-repository `.thimble.toml` rules and `AGENTS.md` support.

## Documentation

| Guide                                        | Covers                                                                               |
| -------------------------------------------- | ------------------------------------------------------------------------------------ |
| [Authentication](docs/authentication.md)     | Tangled OAuth and app passwords, plus Anthropic, OpenAI, OpenRouter, and Codex auth  |
| [Configuration](docs/configuration.md)       | Config precedence, CLI helpers, and every `config.toml` section and default          |
| [Repository setup](docs/repository-setup.md) | Per-repo `.thimble.toml` rules, `AGENTS.md` and `CLAUDE.md` loading, and PR commands |
| [How reviews work](docs/how-reviews-work.md) | Git mirrors, read-only agent tools, SQLite sessions, static analysis, and Landlock   |
| [Deployment](docs/deployment.md)             | Prebuilt GHCR image, Nix layered OCI images, Docker Compose, and the NixOS service   |
| [Observability](docs/observability.md)       | `/healthz`, `/readyz`, `/metrics`, `thimble healthcheck`, and graceful shutdown      |

## Development

```bash
nix develop
just test
nix fmt
nix flake check
```

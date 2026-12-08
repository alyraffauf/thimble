# Authentication

Credentials and API keys stay out of `config.toml`. You need two kinds of credentials to run `thimble`: a Tangled account for posting comments and reading pull requests, and credentials for your chosen model provider.

## Tangled account

### Interactive login

For local or workstation use, sign in with OAuth:

```bash
thimble auth login bot.example.com
```

By default, `thimble` stores OAuth tokens in the OS keyring. If no keyring is available, pass `--insecure` to store credentials in `<data_dir>/auth/credentials.json` instead. You can also pass an app password on the command line or via `--password-stdin`.

Manage stored accounts with these subcommands:

- `thimble auth status` shows the active account.
- `thimble auth list` lists all stored accounts.
- `thimble auth switch <handle-or-did>` changes the active account.
- `thimble auth token` prints the active account's access token.
- `thimble auth logout` removes the active account (pass `--all` to remove every stored account).

To pick an account for a single command without changing the default, pass `--account <handle-or-did>` or set `THIMBLE_ACCOUNT`.

### Headless services and containers

For servers, containers, and systemd units, set `THIMBLE_ACCOUNT` to a handle or DID together with one of these variables:

- `THIMBLE_APP_PASSWORD`: the ATProto app password inline.
- `THIMBLE_APP_PASSWORD_FILE`: path to a file containing the app password.

When `THIMBLE_APP_PASSWORD` or `THIMBLE_APP_PASSWORD_FILE` is set, environment authentication takes precedence over stored keyring or file accounts. `THIMBLE_APP_PASSWORD_FILE` works directly with systemd `LoadCredential`, Docker secrets, agenix, and sops-nix.

## Model providers

Pick a provider in `[agent]` in `config.toml`, with `THIMBLE_AGENT_PROVIDER`, or with `--provider`.

### Anthropic

Set `agent.provider = "anthropic"` and provide an API key with either `ANTHROPIC_API_KEY` or `ANTHROPIC_API_KEY_FILE`. The default model is `claude-sonnet-4-5`.

### OpenAI and OpenAI-compatible servers

Set `agent.provider = "openai"` and provide `OPENAI_API_KEY` or `OPENAI_API_KEY_FILE`. The default model is `gpt-5.4`.

If you set `agent.base_url` to a local OpenAI-compatible endpoint such as Ollama or vLLM, the API key is optional. This provider also works with Gemini's OpenAI-compatible endpoint.

### OpenRouter

Set `agent.provider = "openrouter"` and provide `OPENROUTER_API_KEY` or `OPENROUTER_API_KEY_FILE`. The default model is `anthropic/claude-sonnet-4-5`.

### ChatGPT Codex OAuth

Set `agent.provider = "codex"` to use ChatGPT Codex OAuth against the Codex Responses API. The default model is `gpt-6.2-sol`.

To authenticate interactively with PKCE:

```bash
thimble auth codex login
```

Useful flags and subcommands:

- Pass `--no-browser` on a remote or headless machine to open the printed URL on another device and paste back the final `http://127.0.0.1:1455/auth/callback?...` URL.
- Pass `--insecure` when no OS keyring is available to save the token to `<data_dir>/auth/codex.json`.
- Run `thimble auth codex status` to inspect stored Codex credentials and `thimble auth codex logout` to clear them.

For containers and servers, set `THIMBLE_CODEX_AUTH_FILE` to a mounted JSON file (either `thimble`'s `codex.json` or Codex CLI's `auth.json`). Note that `thimble` rotates refresh tokens in its own `codex.json`, whereas Codex CLI-format files are read-only and must be refreshed externally.

If no `thimble`-managed token is stored and `THIMBLE_CODEX_AUTH_FILE` is unset, `thimble` falls back read-only to `$CODEX_HOME/auth.json` or `~/.codex/auth.json`.

## Pending write attestations

When `thimble` posts a comment to Tangled, it records an ATProto write attestation so the knot and PDS stay consistent. If an attestation fails temporarily, `thimble` saves it under `<data_dir>/attestations` and retries it automatically on startup.

You can inspect or retry pending attestations manually:

```bash
thimble auth attestations list
thimble auth attestations retry
```

# Configuration

`thimble` reads configuration from three sources in this order, from highest precedence to lowest:

1. Command-line flags.
2. `THIMBLE_*` environment variables.
3. `config.toml` (located at `--config`, `$CONFIGURATION_DIRECTORY/config.toml`, `$XDG_CONFIG_HOME/thimble/config.toml`, or `./config.toml`).

Nested TOML keys map to environment variables by replacing `.` with `_` and prefixing `THIMBLE_`. For example, `daemon.health_addr` maps to `THIMBLE_DAEMON_HEALTH_ADDR`. List settings accept comma-separated values in environment variables, such as `THIMBLE_SCOPE_OWNERS="did:plc:alice1234567890abcdefg,did:plc:bob1234567890abcdefghij"`.

## Config commands

- `thimble config init` writes a commented starter `config.toml` to the default config path (use `--path` to choose another path and `--force` to overwrite an existing file).
- `thimble config validate` checks your configuration and resolves configured bot DIDs against ATProto (pass `--resolve=false` to skip network lookups).
- `thimble config show` prints the effective configuration as JSON with secrets redacted.
- `thimble <command> --help` prints all flags for a subcommand.

## Reference

### `[daemon]`

| Key                | Default                                                               | Description                                                      |
| ------------------ | --------------------------------------------------------------------- | ---------------------------------------------------------------- |
| `data_dir`         | `$STATE_DIRECTORY` or `$XDG_DATA_HOME/thimble`                        | Persistent SQLite state, sessions, attestations, and auth files. |
| `state_db`         | `<data_dir>/thimble.db`                                               | Explicit path to the SQLite database file.                       |
| `workspaces_dir`   | `$CACHE_DIRECTORY/workspaces` or `$XDG_CACHE_HOME/thimble/workspaces` | Ephemeral bare git mirrors and pull request worktrees.           |
| `concurrency`      | `2`                                                                   | Maximum number of pull request reviews running at the same time. |
| `review_timeout`   | `10m`                                                                 | Time limit for a single review session.                          |
| `shutdown_timeout` | `45s`                                                                 | Grace period for in-flight reviews on `SIGTERM`.                 |
| `retention_days`   | `30`                                                                  | Days to keep expired SQLite event and session records.           |
| `worktree_ttl`     | `24h`                                                                 | Age after which orphaned worktrees are removed.                  |
| `mirror_ttl`       | `336h`                                                                | Age after which idle bare mirrors are evicted (`0` disables).    |
| `max_workspace_mb` | `2048`                                                                | LRU disk cap in MiB for bare mirrors (`0` disables).             |
| `health_addr`      | `""` (disabled)                                                       | Optional HTTP address for `/healthz`, `/readyz`, and `/metrics`. |
| `log_level`        | `"info"`                                                              | Log verbosity: `debug`, `info`, `warn`, or `error`.              |
| `log_format`       | `"text"`                                                              | Log format: `text` or `json`.                                    |

### `[jetstream]`

| Key              | Default                              | Description                                                                       |
| ---------------- | ------------------------------------ | --------------------------------------------------------------------------------- |
| `host`           | `"jetstream.us-east.bsky.network"`   | Primary Jetstream v2 hostname.                                                    |
| `failover_hosts` | `["jetstream.us-west.bsky.network"]` | Fallback Jetstream v2 hostnames.                                                  |
| `zstd`           | `true`                               | Compress the Jetstream stream with zstd.                                          |
| `api_key`        | `""`                                 | Optional Jetstream API key. Prefer `THIMBLE_JETSTREAM_API_KEY` or `*_FILE`.       |
| `start_cursor`   | `0`                                  | Optional initial Jetstream cursor microsecond timestamp when no cursor is stored. |

### `[tangled]`

| Key           | Default                     | Description                                         |
| ------------- | --------------------------- | --------------------------------------------------- |
| `appview_url` | `"https://api.tangled.org"` | Tangled AppView base URL.                           |
| `git_host`    | `"https://tangled.org"`     | Tangled Git remote host used to clone repositories. |
| `timeout`     | `30s`                       | HTTP timeout for Tangled API calls.                 |

### `[scope]`

Every field in `[scope]` requires immutable ATProto DIDs (`did:plc:...` or `did:web:...`). Handles and `owner/name` strings are rejected because handles and repository names can change or be transferred.

| Key              | Default | Description                                                                |
| ---------------- | ------- | -------------------------------------------------------------------------- |
| `owners`         | `[]`    | Account DIDs. Review pull requests targeting any repository owned by them. |
| `repos`          | `[]`    | Repository DIDs. Review pull requests targeting those repositories.        |
| `authors`        | `[]`    | Account DIDs. Review pull requests authored by them on any repository.     |
| `ignore_authors` | `[]`    | Account DIDs. Ignore all pull request and comment events written by them.  |

### `[triggers]`

| Key                   | Default | Description                                                                                                                |
| --------------------- | ------- | -------------------------------------------------------------------------------------------------------------------------- |
| `on_new_pr`           | `true`  | Start a review automatically when a matching PR is opened.                                                                 |
| `on_new_patch`        | `false` | Start a review automatically on each new patch round.                                                                      |
| `placeholder_comment` | `true`  | Post an in-progress placeholder comment when a job starts and edit it in place with the final review (requires putRecord). |

### `[mentions]`

| Key               | Default           | Description                                                                                        |
| ----------------- | ----------------- | -------------------------------------------------------------------------------------------------- |
| `enabled`         | `true`            | Enable `@mention` commands in pull request bodies and comments.                                    |
| `accounts`        | `[]`              | Bot account DIDs that respond to `@mentions`. Handles are rejected.                                |
| `scope`           | `"configured"`    | Where mentions are accepted: `configured`, `any`, `owners`, or `repos`.                            |
| `allowed_callers` | `"collaborators"` | Who may invoke the bot: `collaborators`, `allowlist`, or `anyone`.                                 |
| `allowlist`       | `[]`              | Account DIDs allowed to invoke the bot when `allowed_callers = "allowlist"`. Handles are rejected. |

### `[agent]`

| Key                | Default          | Description                                                                                            |
| ------------------ | ---------------- | ------------------------------------------------------------------------------------------------------ |
| `provider`         | `"anthropic"`    | Model provider: `anthropic`, `openai`, `openrouter`, or `codex`.                                       |
| `model`            | provider default | Model ID. Defaults to `claude-sonnet-4-5`, `gpt-5.4`, `anthropic/claude-sonnet-4-5`, or `gpt-6.2-sol`. |
| `base_url`         | `""`             | Custom base URL (for example, a local Ollama or vLLM server with `provider = "openai"`).               |
| `reasoning_effort` | `""`             | Reasoning effort where supported: `none`, `minimal`, `low`, `medium`, `high`, or `xhigh`.              |
| `max_turns`        | `24`             | Maximum exploration turns. If no review is posted by then, up to 2 wrap-up turns may only post it.     |
| `max_tokens`       | `8192`           | Maximum output tokens per model response.                                                              |
| `resume_sessions`  | `true`           | Resume stored PR conversations on follow-up mentions and new patch rounds.                             |
| `system_prompt`    | `""`             | Extra instructions appended to the built-in review system prompt.                                      |

### `[checks]`

| Key       | Default | Description                                                                               |
| --------- | ------- | ----------------------------------------------------------------------------------------- |
| `enabled` | `true`  | Run the sandboxed static analysis stage before each full review.                          |
| `timeout` | `3m`    | Total time budget for the static analysis stage before falling back to review without it. |

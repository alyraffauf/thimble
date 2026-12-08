# Repository setup

Repository maintainers can customize how `thimble` reviews a repository without changing the daemon's global configuration.

`thimble` reads `.thimble.toml`, `AGENTS.md`, and `CLAUDE.md` exclusively from the pull request's target branch commit, never from the pull request head. That prevents an untrusted pull request from adding `ignore_paths` or rewriting review instructions to hide a bug.

## Configure `.thimble.toml`

Add a `.thimble.toml` file to the root of your default (or target) branch:

```toml
ignore_paths = [
  "vendor/**",
  "generated/**",
  "*.lock",
]

[[path_instructions]]
path = "internal/auth/**"
instructions = """
Check token expiry, constant-time comparisons, and keyring fallback handling.
Do not flag test fixtures under *_test.go.
"""

[[path_instructions]]
path = "migrations/*.sql"
instructions = "Verify that every migration is idempotent or safely reversible."
```

### Supported keys

- `ignore_paths`: list of glob patterns for files `thimble` should exclude from review focus and nested instruction discovery.
- `path_instructions`: list of `{ path, instructions }` rules. When a pull request touches at least one file matching `path`, `thimble` adds `instructions` and the matched file list to the review prompt. Each instruction entry is capped at 4 KiB.

### Glob rules

Patterns use forward slashes and support `*`, `?`, and `**` (zero or more path segments). A pattern with no `/` and no `**` (such as `*.lock`) matches either the full path or the file's basename.

The `.thimble.toml` file itself is capped at 64 KiB.

## Use `AGENTS.md` and `CLAUDE.md`

During a review, `thimble` checks the target branch commit for `AGENTS.md` and `CLAUDE.md` in two places:

1. The repository root (`AGENTS.md`, `CLAUDE.md`).
2. Ancestor directories of the changed files (after `ignore_paths` filtering), from shallowest to deepest.

Duplicate files with identical content are included once (for example, if `CLAUDE.md` is a symlink to `AGENTS.md`). Each file is capped at 16 KiB, and combined instruction files are capped at 24 KiB per review. Symlinks are followed up to 3 hops only when they stay inside the repository tree.

Static analyzers are not configurable per repository. See [How reviews work](how-reviews-work.md#static-analysis) for details.

## Control reviews with `@mention` commands

On any pull request where mentions are enabled, put the bot's handle and one command on a standalone line of a top-level paragraph:

```text
@bot.example.com review
```

| Command       | Aliases            | Behavior                                                                       |
| ------------- | ------------------ | ------------------------------------------------------------------------------ |
| `review`      | `rereview`, `full` | Run a full review of the current patch, even if automatic reviews are paused.  |
| `walkthrough` | none               | Post a walkthrough of the pull request changes without running a full review.  |
| `pause`       | none               | Pause automatic reviews on this pull request and post a confirmation comment.  |
| `resume`      | none               | Resume automatic reviews on this pull request and post a confirmation comment. |

An optional leading `/` is accepted (`@bot.example.com /pause`). To avoid accidental triggers, `thimble` ignores mentions inside fenced or indented code blocks, inline code, block quotes, lists, headings, HTML blocks, and multi-word prose sentences.

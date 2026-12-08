# Deployment

`thimble` runs cleanly in a container or as a NixOS systemd service. Both setups separate persistent SQLite state from rebuildable Git mirrors and load secrets from files rather than inline configuration.

## Container (Docker or Podman)

### Use the published image

Every push to `main` builds and publishes a Nix layered OCI image to GitHub Container Registry:

```bash
docker pull ghcr.io/alyraffauf/thimble:latest
```

Commit-pinned tags are published as `ghcr.io/alyraffauf/thimble:sha-<git-sha>`.

### Build the OCI image locally with Nix

Build and load the layered image directly without a Dockerfile:

```bash
# Stream straight into Docker or Podman without writing a tarball to disk
nix run .#ociImageStream | docker load

# Or build the OCI tarball into ./result
nix build .#ociImage && docker load < result
```

### Run with Docker Compose

The repository includes a hardened starter [compose.yaml](../compose.yaml). Prepare the secret files so the container user (`1000:1000`) can read them:

```bash
mkdir -p secrets
# Write your Tangled app password and provider API key into ./secrets/
chown 1000:1000 secrets/*
chmod 0400 secrets/*
```

Edit the `environment` block in `compose.yaml` to set your Tangled account, scope DIDs, and model provider, then start the service:

```bash
docker compose up -d
```

The container image is configured for production out of the box:

- Separates persistent state (`/var/lib/thimble`) from rebuildable Git cache (`/var/cache/thimble`).
- Runs as non-root user `thimble` (`1000:1000`) with a read-only root filesystem, `no-new-privileges`, and all Linux capabilities dropped.
- Logs JSON to stderr and exposes `/healthz`, `/readyz`, and `/metrics` on port `8080`.
- Configures a built-in container `Healthcheck` running `/bin/thimble healthcheck`.
- Bundles `git`, `ripgrep`, and every external static analyzer in the image.
- Accepts comma-separated list environment variables (such as `THIMBLE_SCOPE_OWNERS="did:plc:alice1234567890abcdefg,did:plc:bob1234567890abcdefghij"`) and `*_FILE` secret mounts.

If you increase `THIMBLE_DAEMON_SHUTDOWN_TIMEOUT` above the `45s` default, raise `stop_grace_period` in `compose.yaml` by the same amount (the default `75s` allows `45s` for review draining plus `30s` for unwind, health server shutdown, and margin).

## NixOS service

Import `thimble.nixosModules.default` from the flake and enable `services.thimble`:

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

### Module behavior

- **Storage.** Persistent SQLite state lives in systemd `StateDirectory` (`/var/lib/thimble`). Rebuildable Git mirrors and worktrees live in `CacheDirectory` (`/var/cache/thimble/workspaces`).
- **Secrets.** `appPasswordFile`, `anthropicApiKeyFile`, `openaiApiKeyFile`, `openrouterApiKeyFile`, and `jetstreamApiKeyFile` are injected through systemd `LoadCredential`, so they work with agenix, sops-nix, or root-owned secret files.
- **Codex OAuth.** When you set `codexAuthFile`, the service seeds it once into `/var/lib/thimble/auth/codex.json` (`0600`, owned by the service user) so `thimble` can rotate refresh tokens atomically. Codex CLI-format files are not rotated by `thimble` and must be refreshed externally.
- **Graceful shutdown.** The module calculates systemd `TimeoutStopSec` automatically from `settings.daemon.shutdown_timeout` (default `45s` plus `30s` of margin, giving `75s`). Use integer `h`, `m`, and `s` components such as `"45s"`, `"2m"`, or `"1m30s"`.

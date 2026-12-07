{defaultPackage ? null}: {
  config,
  lib,
  pkgs,
  utils,
  ...
}: let
  cfg = config.services.thimble;
  tomlFormat = pkgs.formats.toml {};
  configFile = tomlFormat.generate "thimble-config.toml" cfg.settings;

  seedCodexAuth = pkgs.writeShellScript "thimble-seed-codex-auth" ''
    set -euo pipefail
    target="$STATE_DIRECTORY/auth/codex.json"
    if [ ! -e "$target" ]; then
      ${pkgs.coreutils}/bin/install -d -m 0700 "$STATE_DIRECTORY/auth"
      ${pkgs.coreutils}/bin/install -m 0600 "$CREDENTIALS_DIRECTORY/codex-auth" "$target"
    fi
  '';

  secretCredentials =
    lib.optional (cfg.appPasswordFile != null) "app-password:${cfg.appPasswordFile}"
    ++ lib.optional (cfg.anthropicApiKeyFile != null) "anthropic-api-key:${cfg.anthropicApiKeyFile}"
    ++ lib.optional (cfg.openaiApiKeyFile != null) "openai-api-key:${cfg.openaiApiKeyFile}"
    ++ lib.optional (cfg.openrouterApiKeyFile != null) "openrouter-api-key:${cfg.openrouterApiKeyFile}"
    ++ lib.optional (cfg.codexAuthFile != null) "codex-auth:${cfg.codexAuthFile}"
    ++ lib.optional (cfg.jetstreamApiKeyFile != null) "jetstream-api-key:${cfg.jetstreamApiKeyFile}";

  credentialEnv =
    lib.optional (cfg.appPasswordFile != null) "THIMBLE_APP_PASSWORD_FILE=%d/app-password"
    ++ lib.optional (cfg.anthropicApiKeyFile != null) "ANTHROPIC_API_KEY_FILE=%d/anthropic-api-key"
    ++ lib.optional (cfg.openaiApiKeyFile != null) "OPENAI_API_KEY_FILE=%d/openai-api-key"
    ++ lib.optional (cfg.openrouterApiKeyFile != null) "OPENROUTER_API_KEY_FILE=%d/openrouter-api-key"
    ++ lib.optional (cfg.codexAuthFile != null) "THIMBLE_CODEX_AUTH_FILE=%S/thimble/auth/codex.json"
    ++ lib.optional (cfg.jetstreamApiKeyFile != null) "THIMBLE_JETSTREAM_API_KEY_FILE=%d/jetstream-api-key";

  # Parse a Go duration string into whole seconds. Supports integer h/m/s
  # components in canonical order ("45s", "2m", "1m30s", "1h", "0"); anything
  # else Go accepts (fractions like "1.5m", sub-second units like "500ms",
  # signs, reordered units) throws, because a silently wrong stop timeout lets
  # systemd SIGKILL reviews the daemon is still draining.
  goDurationSeconds = field: value: let
    parts = builtins.match "(([0-9]+)h)?(([0-9]+)m)?(([0-9]+)s)?" value;
    part = i: let
      digits = builtins.elemAt parts i;
    in
      if digits == null
      then 0
      else lib.toIntBase10 digits;
  in
    if !builtins.isString value
    then throw "services.thimble: ${field} must be a Go duration string such as \"45s\", got ${builtins.typeOf value}"
    else if value == "0"
    then 0
    else if value == "" || parts == null
    then throw "services.thimble: ${field} = \"${value}\" is not supported; use integer h/m/s components such as \"45s\", \"2m\" or \"1m30s\""
    else 3600 * part 1 + 60 * part 3 + part 5;

  # systemd must outlast the daemon's whole shutdown sequence before it
  # escalates to SIGKILL: the in-flight review drain (daemon.shutdown_timeout,
  # default 45s, matching internal/config), up to 10s for cancelled reviews to
  # unwind, 5s for the health server to shut down, plus 15s of margin.
  # With the default this is 45 + 10 + 5 + 15 = 75 seconds.
  shutdownTimeoutSec = goDurationSeconds "settings.daemon.shutdown_timeout" (cfg.settings.daemon.shutdown_timeout or "45s");
  timeoutStopSec = shutdownTimeoutSec + 10 + 5 + 15;

  serviceEnv = lib.optionalAttrs (cfg.account != null) {
    THIMBLE_ACCOUNT = cfg.account;
  };
in {
  options.services.thimble = {
    enable = lib.mkEnableOption "thimble automated Tangled pull request reviewer daemon";

    package = lib.mkOption {
      type = lib.types.package;
      default =
        if defaultPackage != null
        then defaultPackage pkgs
        else pkgs.thimble;
      defaultText = lib.literalExpression "pkgs.thimble";
      description = "The thimble package to run.";
    };

    user = lib.mkOption {
      type = lib.types.str;
      default = "thimble";
      description = "User account under which thimble runs.";
    };

    group = lib.mkOption {
      type = lib.types.str;
      default = "thimble";
      description = "Group under which thimble runs.";
    };

    account = lib.mkOption {
      type = lib.types.nullOr lib.types.str;
      default = null;
      example = "bot.example.com";
      description = "Tangled/ATProto handle or DID used by the bot account (sets THIMBLE_ACCOUNT).";
    };

    appPasswordFile = lib.mkOption {
      type = lib.types.nullOr lib.types.path;
      default = null;
      description = "Path to a file containing the ATProto app password (loaded via systemd LoadCredential).";
    };

    anthropicApiKeyFile = lib.mkOption {
      type = lib.types.nullOr lib.types.path;
      default = null;
      description = "Path to a file containing the Anthropic API key (loaded via systemd LoadCredential).";
    };

    openaiApiKeyFile = lib.mkOption {
      type = lib.types.nullOr lib.types.path;
      default = null;
      description = "Path to a file containing the OpenAI API key (loaded via systemd LoadCredential).";
    };

    openrouterApiKeyFile = lib.mkOption {
      type = lib.types.nullOr lib.types.path;
      default = null;
      description = "Path to a file containing the OpenRouter API key (loaded via systemd LoadCredential).";
    };

    codexAuthFile = lib.mkOption {
      type = lib.types.nullOr lib.types.path;
      default = null;
      description = ''
        Path to a Codex OAuth auth JSON file loaded via systemd LoadCredential
        and seeded once into a writable service-owned file under StateDirectory
        (`/var/lib/thimble/auth/codex.json`, mode 0600) so thimble can rotate
        refresh tokens atomically. Note: Codex CLI-format credential files are
        never rotated by thimble and require external refresh.
      '';
    };

    jetstreamApiKeyFile = lib.mkOption {
      type = lib.types.nullOr lib.types.path;
      default = null;
      description = "Path to a file containing the optional Jetstream v2 API key (loaded via systemd LoadCredential).";
    };

    environmentFile = lib.mkOption {
      type = lib.types.nullOr lib.types.path;
      default = null;
      description = "Optional systemd EnvironmentFile for additional secrets or environment variables.";
    };

    settings = lib.mkOption {
      type = tomlFormat.type;
      default = {};
      example = lib.literalExpression ''
        {
          daemon = {
            health_addr = "127.0.0.1:8080";
            log_format = "json";
            max_workspace_mb = 2048;
          };
          scope = {
            owners = [ "did:plc:alice1234567890abcdefg" ];
          };
          mentions = {
            accounts = [ "did:plc:bot1234567890abcdefghij" ];
          };
          agent = {
            provider = "anthropic";
          };
        }
      '';
      description = ''
        Configuration written as TOML and passed to `thimble daemon --config`.
        Persistent state automatically lives in `StateDirectory` (`/var/lib/thimble`)
        and rebuildable git mirrors/worktrees live in `CacheDirectory` (`/var/cache/thimble/workspaces`).
      '';
    };

    extraArgs = lib.mkOption {
      type = lib.types.listOf lib.types.str;
      default = [];
      description = "Additional command-line arguments passed to `thimble daemon`.";
    };
  };

  config = lib.mkIf cfg.enable {
    users.users = lib.mkIf (cfg.user == "thimble") {
      thimble = {
        isSystemUser = true;
        group = cfg.group;
        home = "/var/lib/thimble";
        description = "thimble pull request reviewer daemon";
      };
    };

    users.groups = lib.mkIf (cfg.group == "thimble") {
      thimble = {};
    };

    systemd.services.thimble = {
      description = "thimble automated Tangled pull request reviewer";
      wantedBy = ["multi-user.target"];
      after = ["network-online.target"];
      wants = ["network-online.target"];

      environment = serviceEnv;

      serviceConfig = {
        Type = "simple";
        User = cfg.user;
        Group = cfg.group;
        ExecStartPre = lib.mkIf (cfg.codexAuthFile != null) [seedCodexAuth];
        ExecStart = utils.escapeSystemdExecArgs (
          [
            (lib.getExe cfg.package)
            "daemon"
            "--config"
            configFile
          ]
          ++ cfg.extraArgs
        );
        Restart = "on-failure";
        RestartSec = "5s";
        # SIGTERM only the main daemon so it can drain; review subprocesses
        # (git, ripgrep) keep running until it cancels them, and anything left
        # at TimeoutStopSec gets SIGKILL.
        KillMode = "mixed";
        # Derived from settings.daemon.shutdown_timeout; see timeoutStopSec.
        # A THIMBLE_DAEMON_SHUTDOWN_TIMEOUT set via environmentFile is not
        # seen here, so set the value in settings instead.
        TimeoutStopSec = timeoutStopSec;

        StateDirectory = "thimble";
        StateDirectoryMode = "0750";
        CacheDirectory = "thimble";
        CacheDirectoryMode = "0750";
        WorkingDirectory = "/var/lib/thimble";

        Environment = lib.mkIf (credentialEnv != []) credentialEnv;
        EnvironmentFile = lib.mkIf (cfg.environmentFile != null) cfg.environmentFile;
        LoadCredential = lib.mkIf (secretCredentials != []) secretCredentials;

        # Sandboxing & hardening
        NoNewPrivileges = true;
        PrivateTmp = true;
        PrivateDevices = true;
        ProtectSystem = "strict";
        ProtectHome = true;
        ProtectKernelTunables = true;
        ProtectKernelModules = true;
        ProtectKernelLogs = true;
        ProtectControlGroups = true;
        ProtectClock = true;
        ProtectHostname = true;
        LockPersonality = true;
        MemoryDenyWriteExecute = true;
        RestrictNamespaces = true;
        RestrictRealtime = true;
        RestrictSUIDSGID = true;
        RestrictAddressFamilies = [
          "AF_INET"
          "AF_INET6"
          "AF_UNIX"
        ];
        CapabilityBoundingSet = "";
        AmbientCapabilities = "";
        SystemCallArchitectures = "native";
        UMask = "0027";
      };
    };
  };
}

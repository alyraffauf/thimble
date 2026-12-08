{
  description = "thimble: automated AI pull request reviewer for Tangled";

  inputs = {
    nixpkgs.url = "github:NixOS/nixpkgs/nixpkgs-unstable";
    treefmt-nix = {
      url = "github:numtide/treefmt-nix";
      inputs.nixpkgs.follows = "nixpkgs";
    };
  };

  outputs = {
    self,
    nixpkgs,
    treefmt-nix,
  }: let
    systems = [
      "x86_64-linux"
      "aarch64-linux"
      "aarch64-darwin"
    ];
    forAllSystems = f:
      nixpkgs.lib.genAttrs systems (system: f nixpkgs.legacyPackages.${system});
    treefmtEval = forAllSystems (
      pkgs:
        treefmt-nix.lib.evalModule pkgs {
          projectRootFile = "flake.nix";
          programs = {
            alejandra.enable = true;
            gofumpt = {
              enable = true;
              extra = true;
              priority = 2;
            };
            goimports = {
              enable = true;
              priority = 1;
            };
            prettier.enable = true;
          };
          settings = {
            formatter.goimports.options = [
              "-local"
              "github.com/alyraffauf/thimble"
            ];
            global.excludes = [
              "flake.lock"
              "lexicons/com/**"
              "lexicons/org/**"
              "internal/lex/tangled/**"
            ];
          };
        }
    );
  in {
    formatter = forAllSystems (pkgs: treefmtEval.${pkgs.stdenv.hostPlatform.system}.config.build.wrapper);

    checks = forAllSystems (pkgs: let
      inherit (pkgs) lib;
      inherit (pkgs.stdenv.hostPlatform) system;

      # Evaluate (never build) a minimal NixOS system using the module and
      # return the thimble unit's serviceConfig.
      thimbleServiceConfig = settings:
        (nixpkgs.lib.nixosSystem {
          modules = [
            self.nixosModules.thimble
            {
              nixpkgs.hostPlatform = system;
              boot.isContainer = true;
              system.stateVersion = lib.trivial.release;
              services.thimble = {
                enable = true;
                inherit settings;
              };
            }
          ];
        }).config.systemd.services.thimble.serviceConfig;
      stopSecFor = shutdownTimeout: (thimbleServiceConfig {daemon.shutdown_timeout = shutdownTimeout;}).TimeoutStopSec;
      rejected = shutdownTimeout: !(builtins.tryEval (stopSecFor shutdownTimeout)).success;

      # TimeoutStopSec = shutdown_timeout + 10s post-cancel grace + 5s health
      # server shutdown + 15s margin.
      moduleExpectations = [
        {
          name = "KillMode";
          got = (thimbleServiceConfig {}).KillMode;
          want = "mixed";
        }
        {
          name = "TimeoutStopSec with default shutdown_timeout";
          got = (thimbleServiceConfig {}).TimeoutStopSec;
          want = 75;
        }
        {
          name = "TimeoutStopSec with shutdown_timeout 2m";
          got = stopSecFor "2m";
          want = 150;
        }
        {
          name = "TimeoutStopSec with shutdown_timeout 1m30s";
          got = stopSecFor "1m30s";
          want = 120;
        }
        {
          name = "TimeoutStopSec with shutdown_timeout 1h";
          got = stopSecFor "1h";
          want = 3630;
        }
        {
          name = "TimeoutStopSec with shutdown_timeout 0";
          got = stopSecFor "0";
          want = 30;
        }
        {
          name = "shutdown_timeout 500ms rejected";
          got = rejected "500ms";
          want = true;
        }
        {
          name = "shutdown_timeout 1.5m rejected";
          got = rejected "1.5m";
          want = true;
        }
        {
          name = "integer shutdown_timeout rejected";
          got = rejected 45;
          want = true;
        }
      ];
      moduleFailures = builtins.filter (e: e.got != e.want) moduleExpectations;
      goLintSrc = lib.fileset.toSource {
        root = ./.;
        fileset =
          lib.fileset.fileFilter (
            file:
              file.hasExt "go"
              || file.hasExt "sql"
              || file.hasExt "json"
              || builtins.elem file.name ["go.mod" "go.sum" ".golangci.yml"]
          )
          ./.;
      };
      goModules = self.packages.${system}.thimble.goModules;
    in
      {
        formatting = treefmtEval.${system}.config.build.check self;
        go-lint =
          pkgs.runCommand "thimble-go-lint" {
            nativeBuildInputs = [pkgs.go pkgs.golangci-lint];
          } ''
            export HOME=$(mktemp -d)
            export GOCACHE="$HOME/go-build"
            export GOLANGCI_LINT_CACHE="$HOME/golangci-lint"
            export CGO_ENABLED=0
            cp -r ${goLintSrc} src
            chmod -R u+w src
            ln -s ${goModules} src/vendor
            cd src
            golangci-lint run ./...
            go vet ./...
            touch "$out"
          '';
        go-deadcode =
          pkgs.runCommand "thimble-go-deadcode" {
            nativeBuildInputs = [pkgs.go pkgs.gotools];
          } ''
            export HOME=$(mktemp -d)
            export GOCACHE="$HOME/go-build"
            export CGO_ENABLED=0
            cp -r ${goLintSrc} src
            chmod -R u+w src
            ln -s ${goModules} src/vendor
            cd src
            findings=$(deadcode -test ./...)
            if [ -n "$findings" ]; then
              printf '%s\n' "$findings" >&2
              exit 1
            fi
            touch "$out"
          '';
      }
      // lib.optionalAttrs pkgs.stdenv.hostPlatform.isLinux {
        nixos-module = assert lib.assertMsg (moduleFailures == []) ''
          thimble NixOS module checks failed:
          ${lib.concatMapStringsSep "\n" (e: "  ${e.name}: got ${builtins.toJSON e.got}, want ${builtins.toJSON e.want}") moduleFailures}
        '';
          pkgs.runCommand "thimble-nixos-module-check" {} "touch $out";
      });

    nixosModules = rec {
      thimble = import ./nix/nixos-module.nix {
        defaultPackage = pkgs: self.packages.${pkgs.stdenv.hostPlatform.system}.thimble;
      };
      default = thimble;
    };

    apps = forAllSystems (pkgs:
      pkgs.lib.optionalAttrs pkgs.stdenv.hostPlatform.isLinux {
        ociImageStream = {
          type = "app";
          program = "${self.packages.${pkgs.stdenv.hostPlatform.system}.ociImageStream}";
        };
      });

    packages = forAllSystems (pkgs: let
      # Static analyzers thimble runs on changed files before each review
      # (internal/checks). None of them execute repository code. actionlint's
      # nixpkgs wrapper adds Python for pyflakes; drop it and let actionlint
      # find shellcheck on PATH instead.
      analyzers = [
        pkgs.gitleaks
        pkgs.shellcheck
        (pkgs.actionlint.overrideAttrs (_: {postInstall = "";}))
        pkgs.ruff
        pkgs.biome
        pkgs.deadnix
      ];
      thimble = pkgs.buildGoModule {
        pname = "thimble";
        version = "0.1.0";
        src = self;
        subPackages = ["cmd/thimble"];
        vendorHash = "sha256-0A8C2KqGoKAD88nWTi6u8CM/ZPdNZ4VhmW+NlPzP1xs=";
        ldflags = [
          "-s"
          "-w"
          "-X github.com/alyraffauf/thimble/internal/cli.Version=0.1.0"
        ];
        nativeBuildInputs = [pkgs.makeWrapper];
        postInstall = ''
          wrapProgram $out/bin/thimble \
            --prefix PATH : ${pkgs.lib.makeBinPath ([pkgs.gitMinimal pkgs.ripgrep] ++ analyzers)}
        '';
        meta = with pkgs.lib; {
          description = "Automated AI pull request reviewer daemon for Tangled";
          homepage = "https://github.com/alyraffauf/thimble";
          mainProgram = "thimble";
        };
      };
    in
      {
        inherit thimble;
        default = thimble;
      }
      // pkgs.lib.optionalAttrs pkgs.stdenv.hostPlatform.isLinux (let
        ociImageArgs = {
          name = "thimble";
          tag = thimble.version;
          maxLayers = 100;
          contents = [
            thimble
            pkgs.gitMinimal
            pkgs.ripgrep
            pkgs.tzdata
            pkgs.dockerTools.caCertificates
          ];
          fakeRootCommands = ''
            mkdir -p ./etc ./tmp ./var/lib/thimble ./var/cache/thimble/workspaces ./etc/thimble
            cat > ./etc/passwd <<'EOF'
            root:x:0:0:root:/root:/bin/sh
            thimble:x:1000:1000:thimble:/var/lib/thimble:/sbin/nologin
            EOF
            cat > ./etc/group <<'EOF'
            root:x:0:
            thimble:x:1000:
            EOF
            cat > ./etc/nsswitch.conf <<'EOF'
            passwd: files
            group: files
            hosts: files dns
            EOF
            chmod 1777 ./tmp
            chown -R 1000:1000 ./var/lib/thimble ./var/cache/thimble ./etc/thimble
          '';
          config = {
            User = "1000:1000";
            WorkingDir = "/var/lib/thimble";
            Entrypoint = ["/bin/thimble"];
            Cmd = ["daemon"];
            ExposedPorts = {
              "8080/tcp" = {};
            };
            Volumes = {
              "/var/lib/thimble" = {};
              "/var/cache/thimble" = {};
            };
            StopSignal = "SIGTERM";
            Healthcheck = {
              Test = ["CMD" "/bin/thimble" "healthcheck"];
              Interval = 30000000000;
              Timeout = 5000000000;
              StartPeriod = 15000000000;
              Retries = 3;
            };
            Env = [
              "HOME=/var/lib/thimble"
              "SSL_CERT_FILE=/etc/ssl/certs/ca-bundle.crt"
              "GIT_SSL_CAINFO=/etc/ssl/certs/ca-bundle.crt"
              "TZDIR=${pkgs.tzdata}/share/zoneinfo"
              "XDG_CONFIG_HOME=/etc"
              "THIMBLE_DAEMON_DATA_DIR=/var/lib/thimble"
              "THIMBLE_DAEMON_WORKSPACES_DIR=/var/cache/thimble/workspaces"
              "THIMBLE_DAEMON_LOG_FORMAT=json"
              "THIMBLE_DAEMON_HEALTH_ADDR=0.0.0.0:8080"
            ];
            Labels = {
              "org.opencontainers.image.source" = "https://github.com/alyraffauf/thimble";
            };
          };
        };
      in {
        ociImage = pkgs.dockerTools.buildLayeredImage ociImageArgs;
        ociImageStream = pkgs.dockerTools.streamLayeredImage ociImageArgs;
      }));

    devShells = forAllSystems (pkgs: {
      default = pkgs.mkShell {
        packages = with pkgs; [
          go
          gotools
          golangci-lint
          govulncheck
          git
          ripgrep
          just
          sqlite
          treefmtEval.${pkgs.stdenv.hostPlatform.system}.config.build.wrapper
        ];
      };
    });
  };
}

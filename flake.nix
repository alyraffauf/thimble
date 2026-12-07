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
            gofmt.enable = true;
            prettier.enable = true;
          };
          settings.global.excludes = [
            "flake.lock"
            "lexicons/com/**"
            "lexicons/org/**"
            "internal/lex/tangled/**"
          ];
        }
    );
  in {
    formatter = forAllSystems (pkgs: treefmtEval.${pkgs.stdenv.hostPlatform.system}.config.build.wrapper);

    checks = forAllSystems (pkgs: {
      formatting = treefmtEval.${pkgs.stdenv.hostPlatform.system}.config.build.check self;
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
            --prefix PATH : ${pkgs.lib.makeBinPath [pkgs.gitMinimal pkgs.ripgrep]}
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

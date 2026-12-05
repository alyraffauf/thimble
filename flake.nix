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

    packages = forAllSystems (pkgs: rec {
      thimble = pkgs.buildGoModule {
        pname = "thimble";
        version = "0.1.0";
        src = self;
        subPackages = ["cmd/thimble"];
        vendorHash = "sha256-w7MnvxXdArt1K1XvBqCjUI2lzTe4BflOfgKVqHyFx/0=";
        ldflags = [
          "-s"
          "-w"
          "-X github.com/alyraffauf/thimble/internal/cli.Version=0.1.0"
        ];
        nativeBuildInputs = [pkgs.makeWrapper];
        postInstall = ''
          wrapProgram $out/bin/thimble \
            --prefix PATH : ${pkgs.lib.makeBinPath [pkgs.git pkgs.ripgrep]}
        '';
        meta = with pkgs.lib; {
          description = "Automated AI pull request reviewer daemon for Tangled";
          homepage = "https://github.com/alyraffauf/thimble";
          mainProgram = "thimble";
        };
      };
      default = thimble;
    });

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

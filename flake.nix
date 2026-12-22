{
  description = "chalkos: a toolkit that builds API-driven, immutable Linux distributions from NixOS modules";

  inputs.nixpkgs.url = "github:NixOS/nixpkgs/nixos-unstable";
  # The Go toolchain: the official Go release with the version in go.mod.
  inputs.go-overlay = {
    url = "github:purpleclay/go-overlay";
    inputs.nixpkgs.follows = "nixpkgs";
  };
  # bombon makes the images' software bills of materials. It lists the components of a closure with
  # their nixpkgs metadata.
  inputs.bombon = {
    url = "github:nikstur/bombon";
    inputs.nixpkgs.follows = "nixpkgs";
  };

  outputs =
    {
      self,
      nixpkgs,
      go-overlay,
      bombon,
    }:
    let
      system = "x86_64-linux";
      overlay = import ./nix/overlay { inherit go-overlay; };
      pkgs = nixpkgs.legacyPackages.${system}.extend overlay;
      arm = nixpkgs.legacyPackages.aarch64-linux.extend overlay;
      chalkos = import ./lib { inherit nixpkgs overlay bombon; };
      # testing has the images that the e2e tests boot, and fixtures those that the checks and the
      # documentation evaluate. The packages, checks and apps share them and the documentation.
      testing = import ./nix/testing/images.nix { inherit self pkgs; };
      fixtures = import ./nix/testing/fixtures.nix { inherit self; };
      docs = import ./nix/docs { inherit pkgs self fixtures; };
      # Builds the SBOMs of chalkos's programs and validates SBOMs. An image has its own SBOM in its
      # sbom attribute.
      sbom = chalkos.sbom { inherit pkgs; };
      arguments = {
        inherit
          pkgs
          self
          testing
          fixtures
          docs
          sbom
          ;
      };
    in
    {
      lib = chalkos;
      overlays.default = overlay;
      packages.${system} = import ./nix/outputs/packages.nix arguments;
      packages.aarch64-linux = import ./nix/outputs/packages.nix {
        inherit self;
        pkgs = arm;
        sbom = chalkos.sbom { pkgs = arm; };
      };
      # The images that a release publishes, keyed by repository name, each with its repository and
      # tag.
      releaseImages.${system} = import ./nix/release.nix {
        inherit self;
        inherit (pkgs) lib;
      };
      checks.${system} = import ./nix/checks arguments;
      checks.aarch64-linux = import ./nix/checks/arm64.nix {
        pkgs = arm;
        images = self.packages.aarch64-linux;
      };
      # The names of the checks in each CI tier. The CI workflow reads them.
      ciTiers.${system} = import ./nix/checks/tiers.nix {
        inherit (pkgs) lib;
        names = builtins.attrNames self.checks.${system};
      };
      apps.${system} = import ./nix/outputs/apps.nix arguments;
      devShells.${system}.default = import ./nix/outputs/shell.nix { inherit pkgs self; };
      formatter.${system} = pkgs.nixfmt-tree;
    };
}

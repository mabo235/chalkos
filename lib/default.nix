# chalkos's library, the flake's lib output:
#
# - the helpers that image modules get as chalkosLib, built from chalkos's nixpkgs for other code,
# - images.nix, which builds a cluster's images,
# - e2eCheck, which runs end-to-end tests in chalklab VMs,
# - goRaceCheck, which runs Go tests with the race detector,
# - docs, which builds the documentation sites of chalkos and its flavors,
# - sbom, which builds the SBOMs of images and Go programs,
# - version, chalkos's version.
{
  nixpkgs,
  overlay,
  bombon,
}:
let
  # The SBOM functions of nix/sbom.nix, built from pkgs:
  #
  # - program: the CycloneDX SBOM of a Go program.
  # - validate: the shell functions validate-spdx and validate-cyclonedx. A check that uses them needs
  #   validateInputs on its PATH.
  # - image: an image's SPDX SBOM, which mkImage attaches as sbom.
  #
  # Only image needs bombon, so it is imported lazily.
  sbom =
    { pkgs }:
    import ../nix/sbom.nix {
      inherit pkgs;
      bombon = import bombon { inherit pkgs; };
    };
in
import ./chalkos.nix { inherit (nixpkgs) lib; }
// import ./images.nix {
  defaultNixpkgs = nixpkgs;
  inherit overlay sbom;
}
// import ./e2e.nix {
  defaultNixpkgs = nixpkgs;
  inherit overlay;
}
// import ./go-race.nix
// {
  goInputPinsCheck = import ./go-input-pins.nix;
  docs = import ./docs.nix;
  inherit sbom;
  # chalkos's version, from version.nix, such as "0.1.0".
  version = import ../version.nix;
}

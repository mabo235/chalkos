args@{
  pkgs,
  self,
  sbom,
  ...
}:
let
  inherit (args) testing docs;
  inherit (pkgs.stdenv.hostPlatform) system;
  # chalkctl and chalkbuild as packages of the flake. Their version commands show the git revision
  # they were built from, and their sbom is the CycloneDX SBOM that a release publishes with the
  # binary.
  #
  # Only these two packages get the revision. In a program of the images, or in the chalkbuild that
  # the images' oci attributes run, it would rebuild every image on every commit.
  withRevision =
    program:
    program.overrideAttrs (
      final: old: {
        ldflags = old.ldflags ++ [
          "-X github.com/chalkos-dev/chalkos/pkg/version.Revision=${self.rev or self.dirtyRev or "unknown"}"
        ];
        passthru = old.passthru // {
          sbom = sbom.program final.finalPackage;
        };
      }
    );
in
{
  inherit (pkgs.chalkos)
    chalkcfg
    chalkd
    chalkos-console
    chalkos-module-policy
    chalkos-storage
    ;
  chalkbuild = withRevision pkgs.chalkos.chalkbuild;
  chalkctl = withRevision pkgs.chalkos.chalkctl;
}
// (
  if system == "aarch64-linux" then
    let
      # Plain images without a flavor or a Bootstrap CA, and the installers.
      images = self.lib.mkImages {
        inherit system;
        revision = self.rev or self.dirtyRev or null;
        images = [
          {
            name = "metal";
            platform = "metal";
          }
          {
            name = "kvm";
            platform = "kvm";
          }
          {
            name = "raspberry-pi-4";
            platform = "raspberry-pi-4";
          }
        ];
      };
    in
    images // { raspberry-pi-4-installer = images.installer.raspberryPi4; }
  else
    {
      inherit (pkgs.chalkos)
        chalklab
        chalklab-e2e
        chalkos-hook-fixture
        chalksim
        chalktest-agent
        ;

      test-secureboot = import ../testing/secureboot.nix { inherit pkgs; };
      test-secrets = testing.secrets;

      docs = docs.site;

      test-image = testing.test-metal;
      # The test image for KVM. chalklab runs it in the core cluster test.
      test-kvm-image = testing.test-kvm;
      # The test image for the container platform. The app container-test runs it.
      test-container-image = testing.containerImage;
      # The OCI image layout of the test image, from mkImage's oci.
      test-image-oci = testing.test-metal.oci;
      # The repart definitions of the system region that the test image contains.
      test-repart-definitions = testing.test-metal.nixos.config.environment.etc."chalkos/repart.d".source;
      test-installer = testing.installer;
      test-upgrade-image = testing.upgradeImage;
      test-unhealthy-image = testing.unhealthyImage;
      # A kernel module that is not part of the image. TestUpgrade gives it to a node to test the
      # module policy.
      test-outside-module = testing.outsideModule;

      # An installer without a Bootstrap CA. It accepts any client until it has installed a node.
      installer = self.lib.mkInstaller { };
    }
)

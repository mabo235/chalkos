# Adds pkgs.chalkos with the Go toolchain, the build helpers below and a package for each file of
# nix/packages.
#
# The Go version comes from go.mod, so update Go by changing the go line there. mkImage applies this
# overlay to the images' nixpkgs, so images with another nixpkgs also build chalkos's programs with
# this Go version.
{ go-overlay }:
final: _: {
  chalkos = final.lib.makeScope final.newScope (
    self:
    final.lib.packagesFromDirectoryRecursive {
      inherit (self) callPackage;
      directory = ../packages;
    }
    // {
      go = (go-overlay.lib.mkGoBin final).fromGoModStrict ../../go.mod;
      buildGoProgram = self.callPackage ./build-go-program.nix { };
      # The Go source paths of the whole tree, used by chalkctl, chalklab, the e2e tests and the
      # go-unit and go-lint checks, among others. The other programs list only their own paths, in
      # passthru.goPaths.
      treeGoPaths = import ./go-paths.nix { inherit (final) lib; };
      # Copies part of a package, for images without a shell; see trim-package.nix.
      trimPackage = import ./trim-package.nix {
        inherit (final)
          lib
          runCommand
          patchelf
          removeReferencesTo
          ;
      };
      # Builds a KubeVirt containerDisk from an image directory; see container-disk.nix.
      containerDisk = import ./container-disk.nix {
        inherit (final)
          gnutar
          jq
          lib
          qemu-utils
          runCommand
          stdenv
          ;
      };
      # Adds a Raspberry Pi 4's firmware to an arm64 installer; see raspberry-pi-4-installer.nix.
      raspberryPi4Installer = self.callPackage ./raspberry-pi-4-installer.nix { };
    }
  );
}

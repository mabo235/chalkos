# The images that a release publishes.
#
# - release-eval evaluates each image without building it and checks its repository, tag and
#   annotations.
# - release-image-<name>, with dots in the name as dashes, builds an image, its OCI layout and its
#   SBOM. It checks that the manifest has the annotations from metadata.json and validates the SBOM.
#   For a KVM image it also builds the containerDisk and checks its layout, its layer and the root
#   hash in its annotations.
# - release-container runs the same check on a container image. chalkos releases none, but flavors
#   use the check for theirs.
# - sbom builds and validates the SBOMs of the KVM test image, which the image checks build anyway,
#   and of chalkctl and chalkbuild. A broken SBOM therefore fails before a release.
{
  pkgs,
  self,
  checkLib,
  testing,
  sbom,
  ...
}:
let
  inherit (pkgs) lib;
  inherit (pkgs.stdenv.hostPlatform) system;
  images = self.releaseImages.${system};
  # The check of a release image. chalkbuild inspect reads its OCI layout. The root manifest must
  # have the annotations from metadata.json and, in the container format, the image's name and root
  # hash. The check also covers the SBOM and a KVM image's containerDisk.
  releaseImageCheck =
    name: image:
    pkgs.runCommand "chalkos-release-image-${name}"
      {
        nativeBuildInputs = sbom.validateInputs ++ [ pkgs.chalkos.chalkbuild ];
        expected = builtins.toJSON image.nixos.config.chalkos.imageDirectory.annotations;
        directory = image.nixos.config.system.build.chalkosOCIBuild.directory;
        disk = image.containerDisk or "";
        systemRegion = lib.optionalString (image ? containerDisk) (
          toString image.nixos.config.chalkos.disk.systemRegionSize
        );
      }
      ''
        l=${image.oci}
        blob() { echo "$l/blobs/sha256/''${1#sha256:}"; }
        format=$(chalkbuild inspect --json $l | jq -r .format)
        m=$(blob "$(jq -r '.manifests[0].digest' $l/index.json)")
        # The image's own annotations, without those that a format adds.
        own='.annotations | with_entries(select(.key | startswith("dev.chalkos.image.") | not))'
        jq -e --argjson want "$expected" "$own == \$want" $m
        jq -e --slurpfile md $directory/metadata.json "$own == (\$md[0].annotations // {})" $m
        if [ "$format" = container ]; then
          jq -e --slurpfile md $directory/metadata.json '.annotations
            | ."dev.chalkos.image.name" == $md[0].name and ."dev.chalkos.image.root-hash" == $md[0].rootHash' $m
        fi
        ${sbom.validate}
        validate-spdx ${image.sbom}

        # A KVM image's containerDisk must be a valid layout with one manifest whose blobs match
        # their digests. Its only layer has only disk/chalkos.qcow2, owned by 107:107 and as large
        # as the system region. It has the image's annotations, its name and the root hash from its
        # header.
        if [ -n "$disk" ]; then
          rootHash=$(jq -r .rootHash "$(blob "$(jq -r .config.digest $m)")")
          l=$disk
          jq -e '.imageLayoutVersion == "1.0.0"' $l/oci-layout
          jq -e '.manifests | length == 1' $l/index.json
          (cd $l/blobs/sha256 && for b in *; do echo "$b  $b"; done | sha256sum --check --quiet)
          dm=$(blob "$(jq -r '.manifests[0].digest' $l/index.json)")
          jq -e '.mediaType == "application/vnd.oci.image.manifest.v1+json"
            and .config.mediaType == "application/vnd.oci.image.config.v1+json"
            and (.layers | length == 1)
            and .layers[0].mediaType == "application/vnd.oci.image.layer.v1.tar"' $dm
          layer=$(jq -r '.layers[0].digest' $dm)
          jq -e --arg layer "$layer" '.os == "linux" and .rootfs.diff_ids == [$layer]' \
            "$(blob "$(jq -r .config.digest $dm)")"
          jq -e --argjson want "$expected" --arg name ${image.name} --arg rootHash "$rootHash" \
            '.annotations == $want + {"dev.chalkos.image.name": $name, "dev.chalkos.image.root-hash": $rootHash}' $dm
          entries=$(tar --numeric-owner -tvf "$(blob "$layer")" | awk '{print $2, $6}')
          [ "$entries" = "$(printf '107/107 disk/\n107/107 disk/chalkos.qcow2')" ] || {
            echo "the containerDisk's layer holds, by owner and name: $entries"
            exit 1
          }
          # The qcow2 header has the magic, and the virtual size at offset 24. That must be the size
          # of the system region from chalkos.disk: the ESP and slot A of the built image, plus room
          # for slot B and STATE.
          #
          # tar stops with a broken pipe once head has read the header.
          (tar -xOf "$(blob "$layer")" disk/chalkos.qcow2 || true) | head -c 32 >header
          [ "$(od -An -N4 -tx1 header | tr -d ' \n')" = 514649fb ] || {
            echo "the containerDisk's disk/chalkos.qcow2 is no qcow2 image"
            exit 1
          }
          virtual=$((16#$(od -An -j24 -N8 -tx1 header | tr -d ' \n')))
          state=$(numfmt --from=iec "$(sed -n 's/^SizeMinBytes=//p' ${image}/repart.d/50-state.conf)")
          layout=$(jq --argjson state "$state" \
            '([.[] | .offset + .raw_size] | max) + ([.[] | select(.roothash != null) | .raw_size] | add) + $state + 1048576' \
            ${image}/repart-output.json)
          for want in "$layout" ''${systemRegion:-$layout}; do
            [ "$virtual" = "$want" ] || {
              echo "the containerDisk's disk is $virtual bytes, not the system region's $want (laid out: $layout, chalkos.disk: ''${systemRegion:-null})"
              exit 1
            }
          done
        fi
        touch $out
      '';
in
{
  release-eval = checkLib.evalTests "release-eval" "release evaluation" (
    import ../../test/nix/release.nix { inherit lib self images; }
  );

  sbom =
    pkgs.runCommand "chalkos-sbom"
      {
        nativeBuildInputs = sbom.validateInputs;
        image = testing.test-kvm.sbom;
        chalkctl = self.packages.${system}.chalkctl.sbom;
        chalkbuild = self.packages.${system}.chalkbuild.sbom;
      }
      ''
        ${sbom.validate}
        validate-spdx "$image"
        validate-cyclonedx "$chalkctl"
        validate-cyclonedx "$chalkbuild"
        touch $out
      '';
}
// lib.mapAttrs' (
  name: image:
  lib.nameValuePair "release-image-${lib.replaceStrings [ "." ] [ "-" ] name}" (
    releaseImageCheck name image
  )
) images
// {
  release-container = releaseImageCheck "release-container" (
    self.lib.mkImage {
      name = "release-container";
      platform = "container";
      modules = [
        ../../modules/testing/motd.nix
        {
          chalkos.imageDirectory.annotations."org.opencontainers.image.source" =
            "https://github.com/chalkos-dev/chalkos";
        }
      ];
    }
  );
}

# The images that a release of chalkos publishes, for metal and KVM. Each is keyed by the name of
# its repository below ghcr.io/chalkos-dev/chalkos, <repository>-<platform>.
#
# - Each is an image of mkImages with its repository and tag added. The tag is v<version> from
#   version.nix. The image records it with the commit's revision.
# - They have no Bootstrap CA, so in maintenance mode they accept any client until they are
#   installed.
# - They are unsigned. Whoever enrols Secure Boot keys signs them.
# - Their manifests have chalkos's source, its licence Apache-2.0 and the commit's time as the
#   creation time.
# - A KVM image also has a containerDisk, which a release pushes to <name>-disk with the same tag,
#   such as base-kvm-disk.
{
  self,
  lib,
}:
let
  inherit (self.lib) version;
  tag = "v${version}";
  registry = "ghcr.io/chalkos-dev/chalkos";
  platforms = [
    "metal"
    "kvm"
  ];
  # The commit's time in RFC 3339, from lastModifiedDate, which is YYYYMMDDHHMMSS in UTC.
  created =
    let
      d = builtins.substring;
      date = self.lastModifiedDate;
    in
    "${d 0 4 date}-${d 4 2 date}-${d 6 2 date}T${d 8 2 date}:${d 10 2 date}:${d 12 2 date}Z";
  annotations = {
    "org.opencontainers.image.source" = "https://github.com/chalkos-dev/chalkos";
    "org.opencontainers.image.licenses" = "Apache-2.0";
  }
  // lib.optionalAttrs (self ? lastModifiedDate) {
    "org.opencontainers.image.created" = created;
  };
  # The kinds of images, as { repository; name; modules; }. repository and name are the start of the
  # names of the repository and the image. The list is empty: a release publishes no node images.
  kinds = [ ];
  imagesOf =
    kind:
    let
      images = self.lib.mkImages {
        bootstrapCA = null;
        inherit tag;
        revision = self.rev or self.dirtyRev or null;
        modules = [ { chalkos.imageDirectory.annotations = annotations; } ];
        images = map (platform: {
          name = "${kind.name}-${platform}";
          inherit platform;
          inherit (kind) modules;
        }) platforms;
      };
    in
    map (
      platform:
      let
        name = "${kind.repository}-${platform}";
        image = images."${kind.name}-${platform}";
      in
      lib.nameValuePair name (
        image
        // {
          repository = "${registry}/${name}";
          inherit tag;
          # The image's SPDX SBOM, <name>.spdx.json in a release, with the repository's name and the
          # commit's time.
          sbom = image.sbom.override (
            { inherit name; } // lib.optionalAttrs (self ? lastModifiedDate) { inherit created; }
          );
        }
        # A KVM image's containerDisk goes to <name>-disk with the same tag. It has the same
        # content, so it shares the image's SBOM.
        // lib.optionalAttrs (image ? containerDisk) {
          containerDisk = image.containerDisk // {
            repository = "${registry}/${name}-disk";
            inherit tag;
          };
        }
      )
    ) platforms;
in
lib.listToAttrs (lib.concatMap imagesOf kinds)

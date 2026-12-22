# Links below /usr to programs or directories in the store. /usr is the store's file system,
# read-only and checked by dm-verity, so the links must be part of the image. If chalkos.usr.links
# is set, usually by a flavor, they are added to the store partition.
{
  config,
  lib,
  pkgs,
  ...
}:
let
  inherit (config.chalkos.usr) links;
  # The links as a directory tree, grouped by their first path component below /usr.
  tree = pkgs.runCommand "chalkos-usr-links" { } (
    ''
      mkdir $out
    ''
    + lib.concatStrings (
      lib.mapAttrsToList (path: target: ''
        mkdir -p "$out/$(dirname ${lib.escapeShellArg path})"
        ln -s ${lib.escapeShellArg target} $out/${lib.escapeShellArg path}
      '') links
    )
  );
  tops = lib.unique (map (p: lib.head (lib.splitString "/" p)) (lib.attrNames links));
  inherit (config.image.repart.verityStore.partitionIds) store;
in
{
  options.chalkos.usr.links = lib.mkOption {
    type = lib.types.attrsOf lib.types.path;
    default = { };
    internal = true;
    description = ''
      Symbolic links below /usr by their path relative to it, such as `sbin/iscsiadm`, to
      programs or directories of the store. They live in the store's file system, so they change
      the image's root hash like any other content.
    '';
  };

  config = lib.mkIf (links != { }) {
    # Makes the system reference the tree, so that its closure is in the store partition, the SBOM
    # and the shell checks.
    system.extraDependencies = [ tree ];
    image.repart.partitions.${store}.contents = lib.genAttrs (map (t: "/${t}") tops) (t: {
      source = "${tree}${t}";
    });
  };
}

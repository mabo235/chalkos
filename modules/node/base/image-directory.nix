# The image directory that mkImage returns:
#
# - the raw image, with slot A labelled by its root hash, and repart's report,
# - the system region's repart definitions,
# - the schemas and metadata.json,
# - the contract files of chalkos.imageDirectory.contractFiles, such as a flavored image's
#   orchestration.json and hooks.json.
#
# Its build fails if the image leaves no room for the next one, or if a derivation in
# chalkos.imageDirectory.checks fails, such as the check of the image's rules.
{
  config,
  lib,
  pkgs,
  ...
}:
let
  cfg = config.chalkos.disk;
  # Fails the build if the image leaves too little room for the next one. The limit is 80% of a slot
  # for the store's data, of the verity partition for its hash tree, and of the ESP for the UKIs. An
  # image that is upgraded needs room for three UKIs: those of both slots and the temporary file of
  # an upgrade. Other images need one.
  fits =
    let
      name = lib.defaultTo config.image.repart.name config.chalkos.image.name;
      image = config.system.build.image;
    in
    pkgs.runCommand "${name}-fits"
      {
        nativeBuildInputs = [ pkgs.chalkos.image-size ];
        ukis = if cfg.storeSize == null then 1 else 3;
        storeSize = lib.defaultTo "-" cfg.storeSize;
        storeVeritySize = lib.defaultTo "-" cfg.storeVeritySize;
        inherit (cfg) espSize;
      }
      ''
        chalkos-image-size fits ${name} ${image}/${config.image.fileName} ${image}/repart-output.json \
          ${config.system.build.uki}/${config.system.boot.loader.ukiFile} "$ukis" "$storeSize" "$storeVeritySize" "$espSize"
        touch $out
      '';
  # What chalkctl reads about an image before it validates config or installs it. The root hash is
  # added from systemd-repart's output after the image is built. The revision, tag and annotations
  # are only in metadata.json and not in the store, so they do not change the root hash.
  metadataFields = pkgs.writeText "chalkos-metadata.json" (
    builtins.toJSON {
      schemaVersion = 0;
      inherit (config.system.image) id;
      inherit (config.chalkos.provenance) revision tag;
      name = config.chalkos.image.name;
      platform = config.chalkos.platform.name;
      # The image's flavor, or null for a plain image. chalkctl refuses an image if its flavor is
      # not that of the cluster.
      inherit (config.chalkos) flavor;
      inherit (config.chalkos.imageDirectory) annotations;
    }
  );
  provenance = config.chalkos.provenance;
  # The image's bootstrap CA certificate, /etc/chalkos/bootstrap-ca.pem, in PEM, or null. Clients
  # read it before they boot the image, to refuse one that would refuse their bootstrap client in
  # maintenance mode. The store already has the certificate, so adding it to metadata.json does not
  # change the root hash.
  bootstrapCA =
    if config.chalkos.maintenance.bootstrapCA == null then
      "--argjson bootstrapCA null"
    else
      "--rawfile bootstrapCA ${config.environment.etc."chalkos/bootstrap-ca.pem".source}";
  # Writes the image's metadata.json. The jq expression rootHash returns the root hash, with the
  # additional jq arguments args. For a raw image it reads systemd-repart's report.
  metadataWith =
    {
      name,
      args,
      rootHash,
    }:
    pkgs.runCommand "${name}-metadata.json" { nativeBuildInputs = [ pkgs.jq ]; } ''
      jq ${args} ${bootstrapCA} \
        '. + { rootHash: ${rootHash}, bootstrapCA: $bootstrapCA }' \
        ${metadataFields} > $out
    '';
  metadata = metadataWith {
    name = config.image.repart.name;
    args = "--slurpfile repart ${config.system.build.image}/repart-output.json";
    rootHash = "([$repart[0][] | .roothash // empty] | first)";
  };
  # The commands that link the contract files into dir.
  contractLinks =
    dir:
    lib.concatStrings (
      lib.mapAttrsToList (name: path: ''
        ln -s ${path} ${dir}/${name}
      '') config.chalkos.imageDirectory.contractFiles
    );
in
{
  options.chalkos.imageDirectory.contractFiles = lib.mkOption {
    type = lib.types.addCheck (lib.types.attrsOf lib.types.path) (
      files: lib.all (name: builtins.match "[a-z0-9-]+\\.json" name != null) (lib.attrNames files)
    );
    default = { };
    internal = true;
    description = ''
      Further files of the image's contract by name, each linked at the image directory's root,
      such as the `orchestration.json` and `hooks.json` of `chalkos.orchestration`. A name is
      lower-case letters, digits and dashes, and `.json`.
    '';
  };

  options.chalkos.imageDirectory.checks = lib.mkOption {
    type = lib.types.listOf lib.types.package;
    default = [ ];
    internal = true;
    description = ''
      Derivations whose failure fails the image directory's and the installer's builds: the
      rules, grants and kernel modules checks, and the tests with `chalkos.testsOnBuild`. Unlike
      `system.checks`, they stay out of the system, so a changed check changes neither the
      image's content nor its root hash.
    '';
  };

  options.chalkos.imageDirectory.annotations = lib.mkOption {
    type = lib.types.attrsOf lib.types.str;
    default = { };
    example = {
      "org.opencontainers.image.source" = "https://github.com/example/cluster";
    };
    description = ''
      Annotations of the image's OCI manifest by key, which `metadata.json` records and
      `chalkbuild oci` writes into the manifest. The image sets
      `org.opencontainers.image.revision` and `org.opencontainers.image.version` from mkImage's
      [`revision`](mkimages.md#revision) and [`tag`](mkimages.md#tag) when it is given them, and
      a flavor may add its own.
      Like the revision and tag, they change no root hash.
    '';
  };

  options.chalkos.provenance = {
    revision = lib.mkOption {
      type = lib.types.nullOr lib.types.str;
      default = null;
      description = ''
        The git revision `metadata.json` records; mkImage sets it from its
        [`revision`](mkimages.md#revision) argument.
      '';
    };
    tag = lib.mkOption {
      type = lib.types.nullOr lib.types.str;
      default = null;
      description = ''
        The git tag `metadata.json` records; mkImage sets it from its [`tag`](mkimages.md#tag)
        argument.
      '';
    };
  };

  config.chalkos.imageDirectory.annotations =
    lib.optionalAttrs (provenance.revision != null) {
      "org.opencontainers.image.revision" = provenance.revision;
    }
    // lib.optionalAttrs (provenance.tag != null) {
      "org.opencontainers.image.version" = provenance.tag;
    };

  config.system.build = {
    chalkosImageFits = fits;
    chalkosMetadata = metadata;
    chalkosMetadataWith = metadataWith;
    chalkosContractLinks = contractLinks;
    # The inputs of chalkbuild oci, which writes the image's OCI layout in mkImage's oci: the image
    # directory and any other inputs of the image's format, keyed by flag name. A node image is
    # complete in its directory. A platform whose build writes more sets its own value.
    chalkosOCIBuild = {
      directory = "${config.system.build.chalkosImage}";
      inputs = { };
    };
    chalkosImage =
      let
        image = config.system.build.image;
        raw = config.image.fileName;
      in
      pkgs.runCommand "${config.image.repart.name}-image"
        {
          inherit fits;
          inherit (config.chalkos.imageDirectory) checks;
          nativeBuildInputs = [
            pkgs.jq
            pkgs.chalkos.relabel-partitions
          ];
        }
        ''
          mkdir $out
          # Slot A's labels contain the first 16 hex digits of the store's root hash, which is only
          # known once the image is built. Copy the raw image, keeping its holes, and relabel the
          # slot. The partitions are found by the UUIDs in repart's report. repart-output.json gets
          # the new labels too.
          id=$(jq -r '[.[] | .roothash // empty] | first | .[0:16]' ${image}/repart-output.json)
          cp --sparse=always ${image}/${raw} $out/${raw}
          chmod u+w $out/${raw}
          jq -r --arg id "$id" '.[] | select(.roothash != null)
            | [(.uuid | ascii_downcase), (if (.type | endswith("-verity")) then "store-verity_" else "store_" end) + $id]
            | @tsv' ${image}/repart-output.json | chalkos-relabel-partitions $out/${raw} uuid
          jq --arg id "$id" 'map(
              if .roothash == null then .
              elif (.type | endswith("-verity")) then .label = "store-verity_" + $id
              else .label = "store_" + $id end)' \
            ${image}/repart-output.json > $out/repart-output.json
          ln -s ${config.environment.etc."chalkos/repart.d".source} $out/repart.d
          ln -s ${config.system.build.chalkosSchemas} $out/schemas
          cp ${metadata} $out/metadata.json
          ${contractLinks "$out"}
        '';
  };
}

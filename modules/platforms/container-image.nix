# The container platform's image, as mkImage returns it. It has two parts, from which chalkbuild oci
# writes the image's OCI layout:
#
# - image/: the directory chalkctl reads, with metadata.json, the schemas and the contract files.
# - stream: a program that writes the runnable OCI image as a docker archive, also for docker load.
#
# The OCI image has the system's closure, /etc in the layout that NixOS's setup-etc creates at boot,
# the file that tells chalkd the image's store, and the mount points for the runtime. Its entry
# point is chalkd container-init.
#
# The root hash is the SHA-256 of the system's store path. Like a node's dm-verity root hash, it
# identifies the image's content and its config slot.
{
  config,
  lib,
  pkgs,
  ...
}:
let
  name = config.chalkos.image.name;
  toplevel = config.system.build.toplevel;
  chalkd = pkgs.chalkos.chalkd;
  rootHash = builtins.hashString "sha256" (builtins.unsafeDiscardStringContext toplevel.outPath);
  # The image's root. Its /etc has NixOS's links and .mode files. The Nix store does not keep modes,
  # so the OCI image's layer copies the root and applies them.
  rootfs = pkgs.runCommand "${name}-rootfs" { } ''
    mkdir -p $out/etc
    cp -a ${config.system.build.etc}/etc/. $out/etc/
    chmod -R u+w $out/etc
    ln -s ${config.system.build.etc}/etc $out/etc/static
    mkdir -p $out/etc/chalkos $out/etc/credstore $out/etc/credstore.encrypted
    ln -s ${toplevel} $out/etc/chalkos/system
    echo "usrhash=${rootHash}" > $out/etc/chalkos/cmdline
    # systemd mounts a generated machine ID over the empty file at each start.
    : > $out/etc/machine-id
    # systemd refuses to run with an empty /usr.
    mkdir -p $out/usr/lib
    ln -s ../../etc/os-release $out/usr/lib/os-release
    mkdir -p $out/state $out/var $out/run $out/tmp $out/srv $out/home $out/root $out/proc $out/sys $out/dev
    # container.nix leaves only the sysctls of the network namespace in sysctl.d. Any other key
    # belongs to the host's kernel.
    if grep -HnEv '^[[:space:]]*([#;]|$|-?net\.)' $out/etc/sysctl.d/*.conf; then
      echo "the container platform's /etc/sysctl.d sets keys outside net.*, which are its host kernel's" >&2
      exit 1
    fi
  '';
  stream = pkgs.dockerTools.streamLayeredImage {
    name = "chalkos/${name}";
    tag = builtins.substring 0 12 rootHash;
    # The root as files instead of links into the store. Like setup-etc, copy each entry that has a
    # .mode file with that mode, and link the others. fakeroot keeps the modes and the owner root
    # for the layer.
    fakeRootCommands = ''
      cp -a ${rootfs}/. .
      chmod -R u+w .
      chmod 1777 tmp
      # systemd-tmpfiles cannot change modes on the read-only root.
      chmod 0700 etc/credstore etc/credstore.encrypted root
      find etc -name '*.mode' | while read -r m; do
        f=''${m%.mode}
        mode=$(cat "$m")
        if [ "$mode" != direct-symlink ]; then
          cp --remove-destination "$(readlink -f "$f")" "$f"
          chmod "$mode" "$f"
        fi
        # Every file in the layer belongs to root, so refuse an entry with another owner.
        for owner in "$f.uid" "$f.gid"; do
          if [ -e "$owner" ] && ! grep -qxE '\+0|root' "$owner"; then
            echo "/$f belongs to $(cat "$owner") rather than root, which the container image cannot keep" >&2
            exit 1
          fi
        done
        rm -f "$m" "$f.uid" "$f.gid"
      done
    '';
    config = {
      Entrypoint = [
        (lib.getExe chalkd)
        "container-init"
      ];
      Env = [ "container=docker" ];
      StopSignal = "SIGRTMIN+3";
      # The image's name and root hash, shown by docker inspect. The manifests of the OCI layout
      # have them as annotations.
      Labels = {
        "dev.chalkos.image.name" = name;
        "dev.chalkos.image.root-hash" = rootHash;
      };
    };
  };
  # The shell check of the system, repeated for everything else the OCI image packs.
  noShell = pkgs.runCommand "${name}-oci-no-shell" { } ''
    ${lib.optionalString config.system.build.chalkosShellsChecked ''
      source ${config.system.build.chalkosNoShell}
      chalkosNoShell "the container image" ${
        pkgs.closureInfo {
          rootPaths = [
            rootfs
            chalkd
          ];
        }
      }
    ''}
    touch $out
  '';
  metadata = config.system.build.chalkosMetadataWith {
    inherit name;
    args = "--arg rootHash ${rootHash}";
    rootHash = "$rootHash";
  };
in
{
  # chalkbuild oci writes the OCI layout from the image directory and the stream.
  system.build.chalkosOCIBuild = lib.mkForce {
    directory = "${config.system.build.chalkosImage}/image";
    inputs.stream = "${config.system.build.chalkosImage}/stream";
  };
  system.build.chalkosImage = lib.mkForce (
    pkgs.runCommand "${name}-image"
      {
        inherit noShell;
        inherit (config.chalkos.imageDirectory) checks;
      }
      ''
        mkdir -p $out/image
        cp ${metadata} $out/image/metadata.json
        ln -s ${config.system.build.chalkosSchemas} $out/image/schemas
        ${config.system.build.chalkosContractLinks "$out/image"}
        ln -s ${stream} $out/stream
      ''
  );
}

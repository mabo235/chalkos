# Opens STATE and the volumes of the node's storage section. In the initrd, chalkos-storage unlocks
# and mounts STATE, creates the volumes recorded on it and mounts VAR. In the booted system its
# generator writes units for the remaining volumes.
{
  config,
  lib,
  pkgs,
  utils,
  ...
}:
let
  inherit (pkgs.chalkos) chalkos-storage;
  exe = lib.getExe chalkos-storage;
  initrdSystemd = config.boot.initrd.systemd.package;
  # Tools that chalkos-storage and repart run in the initrd. Other modules already provide mount,
  # udevadm, systemd-repart and systemd-cryptsetup.
  initrdTools = {
    e2fsck = "${pkgs.e2fsprogs}/bin/e2fsck";
    blkid = "${initrdSystemd.util-linux}/bin/blkid";
    mkswap = "${initrdSystemd.util-linux}/bin/mkswap";
    sfdisk = "${initrdSystemd.util-linux}/bin/sfdisk";
    systemd-growfs = "${initrdSystemd}/lib/systemd/systemd-growfs";
  };
  oneshot = {
    unitConfig.DefaultDependencies = false;
    serviceConfig = {
      Type = "oneshot";
      RemainAfterExit = true;
      # Unlock prompts and failures must reach the console.
      StandardOutput = "journal+console";
      StandardError = "journal+console";
    };
  };
  stateDevice = "${utils.escapeSystemdPath "/dev/disk/chalk-boot/state"}.device";
  # chalkos-storage under another name and with fixed arguments. The wrapper is compiled, because
  # nodes have no shell.
  wrap =
    name: args:
    pkgs.runCommand name { nativeBuildInputs = [ pkgs.buildPackages.makeBinaryWrapper ]; } ''
      makeBinaryWrapper ${exe} $out ${args}
    '';
  # chalkos-storage facts runs in chalkd's sandbox, where cryptsetup may not be on the PATH.
  facts = wrap "chalkos-storage-facts" "--set PATH ${
    lib.makeBinPath [ pkgs.cryptsetup ]
  } --add-flags facts";
  # The generator's --exec-path flags, one per path declared in exec-paths.nix.
  execPathFlags = lib.mapAttrsToList (
    path: p:
    assert lib.assertMsg (
      builtins.match "/[^ =']+" path != null
    ) "chalkos.storage.execPaths: ${path} is no absolute path without spaces, = or '";
    "--exec-path ${path}=exec,${lib.optionalString (!p.suid) "no"}suid,${
      lib.optionalString (!p.dev) "no"
    }dev"
  ) config.chalkos.storage.execPaths;
in
{
  # What the rules of the storage kinds read from the machine: the storage section recorded on
  # STATE, what the delivered disk references find, and whether the fallback secret opens the node's
  # keyslot. The rules are in kinds/builtin/storage.nix.
  chalkos.facts = {
    recorded.file = "/state/storage/storage.json";
    disks.command = "${facts} disks";
    fallback = {
      command = "${facts} fallback";
      inputs = [ "fallbackSecret" ];
    };
  };

  boot.initrd = {
    # Adds systemd-cryptsetup and the TPM2 token plugin without a crypttab. STATE and VAR are
    # unlocked at runtime, because the same image serves encrypted and unencrypted nodes.
    luks.forceLuksSupportInInitrd = true;
    # repart formats volumes in the initrd.
    supportedFilesystems = {
      ext4 = true;
      xfs = true;
      btrfs = true;
    };
    systemd = {
      extraBin = initrdTools;
      storePaths = [ exe ] ++ lib.attrValues initrdTools;

      services.chalkos-state = lib.mkMerge [
        oneshot
        {
          description = "Unlock and mount STATE";
          requires = [ stateDevice ];
          after = [
            stateDevice
            "systemd-repart.service"
            "initrd-root-fs.target"
            # systemd starts tpm2.target once a TPM reported by the firmware is usable. Only order
            # after it: requiring it would wait for a TPM on nodes that have none.
            "tpm2.target"
          ];
          before = [
            "initrd-fs.target"
            # initrd-parse-etc.service reloads systemd and restarts initrd-fs.target. After it,
            # initrd-cleanup.service stops udevd for the switch to the booted system. STATE must
            # open before both. systemd-cryptsetup waits for udevd, and a reload during the open
            # once let the initrd reach initrd.target without STATE, so that the unlock waited
            # forever.
            "initrd-parse-etc.service"
          ];
          requiredBy = [ "initrd-fs.target" ];
          serviceConfig.ExecStart = "${exe} state";
        }
      ];

      services.chalkos-storage = lib.mkMerge [
        oneshot
        {
          description = "Create volumes and mount VAR";
          requires = [ "chalkos-state.service" ];
          after = [
            "chalkos-state.service"
            "tpm2.target"
          ];
          before = [
            "initrd-fs.target"
            # This also unlocks volumes; see chalkos-state.
            "initrd-parse-etc.service"
          ];
          requiredBy = [ "initrd-fs.target" ];
          # By default repart puts large temporary files in /var/tmp, which does not exist yet.
          environment.TMPDIR = "/tmp";
          serviceConfig.ExecStart = "${exe} initrd";
        }
      ];
    };
  };

  # btrfs support adds btrfs-progs to the initrd, the system and the fsck and makefs units. This
  # copy leaves out fsck.btrfs, a bash script that checks nothing. systemd-fsck skips a file system
  # without a fsck.<type>. A copy is enough and avoids rebuilding btrfs-progs, because the tools do
  # not reference the original, and btrfsck links to btrfs within the copy.
  #
  # containerd builds against the headers of btrfs-progs but does not reference it. It is built
  # against the original, so that it still comes from the binary cache. The overlay goes first, so
  # that a flavor's module can overlay containerd again.
  nixpkgs.overlays = lib.mkBefore [
    (final: prev: {
      btrfs-progs = final.chalkos.trimPackage {
        from = prev.btrfs-progs;
        drop = [ "bin/fsck.btrfs" ];
      };
      containerd = prev.containerd.override { inherit (prev) btrfs-progs; };
    })
  ];

  # The booted system also mounts the remaining volumes, which may use other file systems, and swap.
  boot.supportedFilesystems = {
    xfs = true;
    btrfs = true;
  };

  systemd.generators.chalkos-storage = wrap "chalkos-storage-generator" "--add-flags '${
    lib.concatStringsSep " " (
      [
        "generate"
        "--cryptsetup"
        "${config.systemd.package}/bin/systemd-cryptsetup"
      ]
      ++ execPathFlags
    )
  }'";
}

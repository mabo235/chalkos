# The system region: the ESP, the store slots A and B (verity hash and erofs data) and STATE. VAR
# and further volumes come from the node's storage section; see storage.nix.
{
  config,
  lib,
  pkgs,
  modulesPath,
  utils,
  ...
}:
let
  cfg = config.chalkos.disk;
  # The GPT type UUID for a partition label, made from a hash. pkg/storage's PartitionType computes
  # the same UUID for VAR and the volumes. repart matches existing partitions to definitions by
  # type. A separate type per label keeps a new partition from taking over another one.
  partitionType =
    label:
    let
      h = builtins.hashString "sha256" "chalkos-partition-type:${label}";
      part = start: len: builtins.substring start len h;
    in
    "${part 0 8}-${part 8 4}-${part 12 4}-${part 16 4}-${part 20 12}";
  inherit (pkgs.stdenv.hostPlatform) efiArch;
  inherit (config.image.repart.verityStore) partitionIds;
  # The system region's repart definitions, built the way NixOS builds them for the initrd.
  systemDefinitions = utils.systemdUtils.lib.definitions "repart.d" (pkgs.formats.ini {
    listsAsDuplicateKeys = true;
  }) (lib.mapAttrs (_: partition: { Partition = partition; }) config.systemd.repart.partitions);
  fixed =
    size:
    lib.optionalAttrs (size != null) {
      SizeMinBytes = size;
      SizeMaxBytes = size;
    };
  # A store partition of the image. If size is null, it is as large as its contents.
  storePartition = size: { Minimize = if size == null then "best" else "off"; } // fixed size;
  # A size in chalkos.disk's format as bytes: a number, possibly with a fraction, and optionally a
  # unit in powers of 1024. null for anything else.
  bytes =
    size:
    let
      m = builtins.match "([0-9]+(\\.[0-9]+)?) *([BKMGT]?)" size;
      units = {
        "" = 1;
        B = 1;
        K = 1024;
        M = 1024 * 1024;
        G = 1024 * 1024 * 1024;
        T = 1024 * 1024 * 1024 * 1024;
      };
    in
    if m == null then null else builtins.fromJSON (builtins.elemAt m 0) * units.${builtins.elemAt m 2};
  espBytes = bytes cfg.espSize;
  stateBytes = bytes cfg.stateSize;
  arch =
    {
      x86_64 = "x86-64";
      arm64 = "arm64";
    }
    .${pkgs.stdenv.hostPlatform.linuxArch};
  # Links to the disk that systemd-boot was loaded from and to its partitions by label. A second
  # disk with the same image or the same labels never gets these links.
  bootDiskRules = ''
    SUBSYSTEM=="block", ENV{DEVTYPE}=="disk", ENV{ID_PART_GPT_AUTO_ROOT_DISK}=="1", SYMLINK+="disk/chalk-boot-disk"
    SUBSYSTEM=="block", ENV{DEVTYPE}=="partition", ENV{ID_PART_GPT_AUTO_ROOT_DISK}=="1", ENV{ID_PART_ENTRY_NAME}=="?*", SYMLINK+="disk/chalk-boot/$env{ID_PART_ENTRY_NAME}"
  '';
in
{
  imports = [ "${modulesPath}/image/repart.nix" ];

  options.chalkos.disk = {
    espSize = lib.mkOption {
      type = lib.types.str;
      default = "1G";
      description = "Size of the EFI system partition, which holds the UKIs of both slots; at least 260M, the smallest systemd-repart formats as vfat.";
    };
    storeSize = lib.mkOption {
      type = lib.types.nullOr lib.types.str;
      default = "3G";
      description = ''
        Size of each store slot's erofs data partition; null sizes it to its contents, for
        images that are never upgraded.
      '';
    };
    storeVeritySize = lib.mkOption {
      type = lib.types.nullOr lib.types.str;
      default = "128M";
      description = ''
        Size of each store slot's dm-verity hash partition; null sizes it to its contents. The
        image build fails when the hash tree takes more than 80% of it. With 4 KiB blocks the
        tree needs up to about 1/128 of storeSize.
      '';
    };
    stateSize = lib.mkOption {
      type = lib.types.str;
      default = "128M";
      description = "Size of the STATE partition holding the node's config and secrets; at least 64M, the smallest encrypted ext4 partition systemd-repart makes.";
    };
    systemRegionSize = lib.mkOption {
      type = lib.types.nullOr lib.types.int;
      readOnly = true;
      internal = true;
      description = ''
        The bytes the system region takes from the start of a disk: 1 MiB for the GPT, the ESP,
        both store slots, STATE and 1 MiB for the backup GPT. Null when a store size is null,
        since slot A's size is then known only once the image is built. The containerDisk is
        this large, so a first boot finds room for slot B and STATE.
      '';
    };
  };

  config = {
    chalkos.disk.systemRegionSize =
      let
        mib = 1024 * 1024;
        sizes = map (s: if s == null then null else bytes s) [
          cfg.storeSize
          cfg.storeVeritySize
        ];
      in
      if lib.elem null sizes || espBytes == null || stateBytes == null then
        null
      else
        builtins.floor (mib + espBytes + 2 * lib.foldl' builtins.add 0 sizes + stateBytes + mib);

    assertions = [
      # systemd-repart always makes a vfat ESP at least 260 MiB, whatever the definition says. A
      # smaller size here would not match an installed disk when the two are compared.
      {
        assertion = espBytes != null && espBytes >= 260 * 1024 * 1024;
        message = "chalkos.disk.espSize must be at least 260M, the smallest ESP systemd-repart formats as vfat; it is ${builtins.toJSON cfg.espSize}";
      }
      # systemd-repart makes a new ext4 partition at least 32 MiB, and an encrypted one 32 MiB
      # larger for the LUKS2 metadata. It would enlarge a smaller STATE, which then no longer
      # matches its definition.
      {
        assertion = stateBytes != null && stateBytes >= 64 * 1024 * 1024;
        message = "chalkos.disk.stateSize must be at least 64M, the smallest encrypted ext4 partition systemd-repart makes; it is ${builtins.toJSON cfg.stateSize}";
      }
    ];

    image.repart = {
      enable = true;
      name = lib.mkDefault "chalkos";
      verityStore.enable = true;
      # An image written to a disk boots its UKI as generation 1, like after an install. An upgrade
      # numbers its UKI one above the highest generation on the ESP.
      verityStore.ukiPath = "/EFI/Linux/${config.system.image.id}_1.efi";
      mkfsOptions.erofs = [
        # repart formats erofs with the 512-byte sector size, but libblkid rejects checksummed erofs
        # with blocks of 1 KiB or less. Without a detected file system, udev never marks the verity
        # device ready, and the initrd times out waiting for /dev/mapper/usr.
        "-b 4096"
        # zstd 9 with 64 KiB clusters is within 3% of the size of zstd 15 and builds in a sixth of
        # the time. The kernel's erofs can read zstd and deflate, but not LZMA. Upgrades send the
        # compressed store.
        "-zzstd,level=9"
        "-C65536"
      ];
      partitions = {
        ${partitionIds.esp} = {
          contents."/EFI/BOOT/BOOT${lib.toUpper efiArch}.EFI".source =
            "${config.systemd.package}/lib/systemd/boot/efi/systemd-boot${efiArch}.efi";
          repartConfig = {
            Type = "esp";
            Format = "vfat";
          }
          // fixed cfg.espSize;
        };
        # A slot's labels contain the store's root hash, which is only known after the image is
        # built. chalkosImage therefore relabels slot A, as an upgrade labels the slot it writes.
        # The boot finds the store by partition UUID, never by label.
        ${partitionIds.store-verity}.repartConfig = storePartition cfg.storeVeritySize // {
          # dm-verity refuses blocks smaller than the disk's logical block size, so 512-byte blocks
          # would not work on 4Kn disks. With 4 KiB blocks the hash tree, which every upgrade sends,
          # is also an eighth of the size.
          VerityDataBlockSizeBytes = 4096;
          VerityHashBlockSizeBytes = 4096;
        };
        ${partitionIds.store}.repartConfig = storePartition cfg.storeSize;
      };
    };

    # On first boot, add slot B and STATE after the partitions of the image. repart matches
    # definitions to existing partitions by type, in the order of the file names. The installer
    # creates the partitions of a whole disk from the same definitions. That is why they format the
    # ESP, which repart never does to an existing one.
    systemd.repart.partitions = {
      "00-esp" = {
        Type = "esp";
        Format = "vfat";
      }
      // fixed cfg.espSize;
      "10-store-verity-a" = {
        Type = "usr-${arch}-verity";
      }
      // fixed cfg.storeVeritySize;
      "20-store-a" = {
        Type = "usr-${arch}";
      }
      // fixed cfg.storeSize;
      "30-store-verity-b" = {
        Type = "usr-${arch}-verity";
        Label = "_empty";
      }
      // fixed cfg.storeVeritySize;
      "40-store-b" = {
        Type = "usr-${arch}";
        Label = "_empty";
      }
      // fixed cfg.storeSize;
      "50-state" = {
        # STATE has its own type, like VAR and the volumes, so that no other definition takes it
        # over.
        Type = partitionType "state";
        Label = "state";
        Format = "ext4";
        Encrypt = "tpm2";
      }
      // fixed cfg.stateSize;
    };

    boot.initrd = {
      # The initrd is in the UKI, which goes to the ESP and is part of every upgrade. zstd 19 makes
      # it a tenth smaller than NixOS's level 10.
      compressorArgs = [
        "-19"
        "-T0"
      ];
      # The root is a tmpfs, so repart needs these links to find the disk systemd-boot was loaded
      # from.
      services.udev.rules = bootDiskRules;
      systemd.repart = {
        enable = true;
        device = "/dev/disk/chalk-boot-disk";
        extraArgs = [ "--tpm2-pcrs=7" ];
      };
    };
    services.udev.extraRules = bootDiskRules;

    # The ESP, where upgrades write UKIs and systemd-bless-boot marks a boot good. It is mounted on
    # use and unmounted when idle, so that a power cut rarely hits its FAT while it is in use. Only
    # root can access its files, and nothing runs from it, because the firmware and not the system
    # reads the UKIs.
    fileSystems."/efi" = {
      device = "/dev/disk/chalk-boot/esp";
      fsType = "vfat";
      options = [
        "fmask=0177"
        "dmask=0077"
        "noexec"
        "nosuid"
        "nodev"
        "nofail"
        "x-systemd.automount"
        "x-systemd.idle-timeout=1min"
      ];
    };
    # systemd-boot-random-seed.service refreshes the boot loader's random seed there.
    # systemd-bless-boot.service marks a boot good there and does not have to search for the ESP.
    boot.loader.efi.efiSysMountPoint = "/efi";
    systemd.services.systemd-bless-boot.environment.SYSTEMD_ESP_PATH = "/efi";

    # Part of the image, because an install recreates STATE from these definitions, and the
    # installer creates the partitions of the target disk from them.
    environment.etc."chalkos/repart.d".source = systemDefinitions;
  };
}

# The installer: the node modules with chalkd in maintenance mode. It writes an image to another
# disk and installs the node there. It has no storage section and never creates or opens STATE, so
# it does not change the medium it boots from.
#
# It is built as a raw image and as an ISO that boots from a CD and from a USB disk. The ISO has an
# ISO 9660 file system with the raw image's ESP as its El Torito boot image, followed by the store
# partitions. A GPT describes the ESP and the store.
{
  config,
  lib,
  pkgs,
  ...
}:
let
  image = config.system.build.image;
  raw = "${image}/${config.image.fileName}";
  # GPT partition types by the names repart reports, in upper case as sfdisk prints them. A test in
  # pkg/arch compares the file with its table of architectures.
  gptTypes = lib.importJSON ../../pkg/arch/gpt-types.json;
  iso =
    pkgs.runCommand "${config.image.repart.name}-iso"
      {
        nativeBuildInputs = [
          pkgs.xorriso
          pkgs.jq
          pkgs.util-linux
          pkgs.chalkos.relabel-partitions
        ];
      }
      ''
        mkdir -p $out tree/boot
        # One line per partition: type, GPT type, PARTUUID, label, offset, size.
        jq -r --argjson types '${builtins.toJSON gptTypes}' \
          '.[] | [.type, $types[.type], .uuid, .label, .offset, .raw_size] | @tsv' \
          ${image}/repart-output.json > partitions.tsv
        args=()
        n=3
        while IFS=$'\t' read -r type gpt uuid label offset size; do
          # The ESP is a file inside the ISO 9660 file system, so that firmware finds it as the El
          # Torito boot image. The store partitions follow the file system.
          file=$label
          if [[ $type == esp ]]; then file=tree/boot/esp.img; fi
          dd if=${raw} of=$file iflag=skip_bytes,count_bytes skip=$offset count=$size status=none
          if [[ $type != esp ]]; then
            args+=(-append_partition $n $gpt $file)
            n=$((n + 1))
          fi
        done < partitions.tsv

        iso=$out/${config.image.baseName}.iso
        xorriso -as mkisofs -o $iso -V CHALKOS_INSTALLER \
          -e boot/esp.img -no-emul-boot --efi-boot-part --efi-boot-image \
          "''${args[@]}" -appended_part_as_gpt \
          tree

        # The initrd finds the store by the PARTUUIDs derived from its verity root hash, so the GPT
        # needs the image's partition UUIDs and labels.
        awk -F '\t' -v OFS='\t' '{ print $2, $4, $3 }' partitions.tsv |
          chalkos-relabel-partitions $iso type

        # The ISO's partitions in the format of repart-output.json, for chalkbuild sign.
        sfdisk --json $iso | jq --argjson types '${builtins.toJSON gptTypes}' '
          ($types | to_entries | map({key: .value, value: .key}) | from_entries) as $names
          | [.partitiontable.partitions[] | select($names[.type])
             | {type: $names[.type], label: .name, uuid: (.uuid | ascii_downcase), offset: (.start * 512), raw_size: (.size * 512)}]' \
          > $iso.json
      '';
in
{
  system.image.id = "chalkos-installer";
  image.repart.name = "chalkos-installer";

  chalkos.disk = {
    # Room for one UKI, because the installer is never upgraded.
    espSize = lib.mkDefault "260M";
    storeSize = null;
    storeVeritySize = null;
  };

  # Do not create slot B or STATE on the installer's own medium.
  boot.initrd.systemd.repart.enable = lib.mkForce false;
  boot.initrd.systemd.services.chalkos-state.enable = false;
  boot.initrd.systemd.services.chalkos-storage.enable = false;
  systemd.services.chalkos-config.enable = false;

  # Keep LVM from activating logical volumes. Its udev rules would activate the volume groups on the
  # target disk, both in the initrd and later. The active volumes would keep the disk's partitions
  # busy, and the install could neither partition nor wipe the disk. lvm2 itself is still needed for
  # its device-mapper udev rules, which the store's verity device uses.
  environment.etc."lvm/lvm.conf".text = "activation/auto_activation_volume_list = [ ]";
  boot.initrd.systemd.contents."/etc/lvm/lvm.conf".text =
    "activation/auto_activation_volume_list = [ ]";

  systemd.services.chalkd.environment.CHALKD_INSTALLER = "1";

  # Settings that make the image an installer. mkImages's installer.modules must not change them.
  assertions = [
    {
      assertion = config.systemd.services.chalkd.enable;
      message = "the installer runs chalkd, which installs the nodes; mkImages's installer.modules must not disable systemd.services.chalkd";
    }
    {
      assertion = config.systemd.services.chalkd.environment.CHALKD_INSTALLER or null == "1";
      message = "chalkd runs as the installer with CHALKD_INSTALLER=1; mkImages's installer.modules must not change systemd.services.chalkd.environment.CHALKD_INSTALLER";
    }
    {
      assertion = config.chalkos.platform.name == null;
      message = "the installer installs images of every platform and belongs to none; mkImages's installer.modules must not set chalkos.platform.name";
    }
  ];

  # Common disk and CD-ROM controllers, so the installer boots and finds target disks on most
  # machines and VMs.
  boot.initrd.availableKernelModules = [
    "ahci"
    "nvme"
    "sr_mod"
    "uas"
    "usb_storage"
    "virtio_blk"
    "virtio_pci"
    "virtio_scsi"
    "xhci_pci"
  ];
  # Linux shows no partitions on a CD-ROM. systemd's udev rules attach a partitioned loop device,
  # systemd-loop@.service, to the CD-ROM with the ESP that the machine booted from. It shows the
  # partitions in the ISO's GPT.
  #
  # Do not attach a second loop device. dm-verity could then take the store from one and its hash
  # tree from the other. After the initrd, udev would also find no boot disk, so systemd would never
  # see the ESP's link and /efi would not be mounted.

  system.build.chalkosInstaller =
    pkgs.runCommand "chalkos-installer"
      {
        fits = config.system.build.chalkosImageFits;
        # The image's checks, such as those of its rules and kernel modules, must pass for the
        # installer too.
        inherit (config.chalkos.imageDirectory) checks;
      }
      ''
        mkdir $out
        ln -s ${image}/* $out/
        ln -s ${iso}/* $out/
        cp ${config.system.build.chalkosMetadata} $out/metadata.json
      '';
}

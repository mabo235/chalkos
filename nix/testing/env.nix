# Tools and variables for the Go tests, shared by the dev shell, the flake checks and the apps.
{ pkgs, self }:
let
  chalkPkgs = self.packages.${pkgs.stdenv.hostPlatform.system};
  secureboot = chalkPkgs.test-secureboot;
in
rec {
  tools = [
    # The headless QEMU from the binary cache. The tests deny it io_uring, because its main loop
    # then loses TPM emulator commands.
    pkgs.qemu_test
    pkgs.swtpm
    # sbverify and sbsign, for checking the signatures that the signing tests write.
    pkgs.sbsigntool
    # mtools and fsck.vfat check the file systems that the FAT tests write. systemd-repart runs
    # mkfs.vfat when the install tests lay out a disk.
    pkgs.mtools
    pkgs.dosfstools
    # veritysetup, for checking the trees of the verity tests.
    pkgs.cryptsetup
    # openssl, for checking the signatures of the module policy's signing test.
    pkgs.openssl
    # The upgrade tests partition a disk image with sfdisk. systemd-repart runs blkid and the file
    # system tools when the install tests lay out a disk.
    pkgs.util-linux
    pkgs.e2fsprogs
    # Networking between VMs, and the forwards to registries that the tests serve.
    pkgs.vde2
    pkgs.socat
    # ip, for the tests of the virtual IPs, which run in their own network namespace.
    pkgs.iproute2
  ];

  vars = {
    CHALKLAB_OVMF_CODE = "${pkgs.OVMFFull.fd}/FV/OVMF_CODE.fd";
    CHALKLAB_OVMF_VARS = "${pkgs.OVMFFull.fd}/FV/OVMF_VARS.fd";
    CHALKLAB_OVMF_VARS_ENROLLED = "${secureboot}/OVMF_VARS.enrolled.fd";
    CHALKLAB_SB_KEYS = "${secureboot}";
    # Any valid PE binary works for the signing tests; systemd-boot is small and always available.
    CHALKOS_TEST_EFI = "${pkgs.systemd}/lib/systemd/boot/efi/systemd-bootx64.efi";
    # The systemd-repart that the images run. The install tests lay out disk images with it. systemd
    # itself is not on the PATH.
    CHALKOS_TEST_REPART = "${pkgs.systemd}/bin/systemd-repart";
    # The install tests also lay out a disk like that of an installed test image.
    CHALKOS_TEST_IMAGE_DEFINITIONS = "${chalkPkgs.test-repart-definitions}";
    # The firmware of the Raspberry Pi 4 installer, which the install tests compare with its pins.
    CHALKOS_TEST_PI4_FIRMWARE = "${pkgs.chalkos.raspberry-pi-4-firmware}";
    # The console font of the test images, with which the e2e tests read a VM's screen. Must match
    # console.font in modules/testing/test-image.nix.
    CHALKLAB_CONSOLE_FONT = "${pkgs.kbd}/share/consolefonts/default8x16.psfu.gz";
  };

  # The secrets and fixtures of the test clusters, from which the e2e checks install nodes.
  e2e = {
    secrets = "${chalkPkgs.test-secrets}/test.json";
    fixtures = ../../test/fixtures/clusters;
  };

  # The variables for the image directories that the e2e tests boot.
  imageDirs = pkgs.lib.mapAttrs (_: dir: "${dir}") {
    CHALKLAB_IMAGE_DIR = chalkPkgs.test-image;
    CHALKLAB_KVM_IMAGE_DIR = chalkPkgs.test-kvm-image;
    CHALKLAB_UPGRADE_IMAGE_DIR = chalkPkgs.test-upgrade-image;
    CHALKLAB_UNHEALTHY_IMAGE_DIR = chalkPkgs.test-unhealthy-image;
    CHALKLAB_INSTALLER_DIR = chalkPkgs.test-installer;
    CHALKLAB_GENERIC_INSTALLER_DIR = chalkPkgs.installer;
  };
}

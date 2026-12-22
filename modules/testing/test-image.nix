# The image for the chalklab e2e tests: the base modules and the probe, with small partitions.
{
  config,
  lib,
  pkgs,
  ...
}:
{
  imports = [ ./probe.nix ];

  # The probe, chalktest-ask and the checks and diagnostics of the test images are shell scripts.
  chalkos.shell.allow = true;

  chalkos.disk = {
    espSize = "260M";
    storeSize = "2G";
    storeVeritySize = "64M";
    stateSize = "64M";
  };

  # chalklab attaches disks as virtio-blk-pci, so the initrd needs the driver to find the store. The
  # kvm platform already loads it. The metal platform does not, because real machines have no virtio
  # disks, but its test images run under QEMU too.
  boot.initrd.availableKernelModules = lib.mkMerge [
    (lib.mkIf (config.chalkos.platform.name != "kvm") [
      "virtio_pci"
      "virtio_blk"
    ])
    # systemd imports the SMBIOS credentials, such as that of chalktest-ask below, once in the
    # initrd. It needs dmi_sysfs to read them.
    [ "dmi_sysfs" ]
  ];

  # The image-oci check looks for this annotation on the test image's manifest.
  chalkos.imageDirectory.annotations."org.opencontainers.image.source" =
    "https://github.com/chalkos-dev/chalkos";

  # Keep the first serial port readable. The probe writes its facts there, whichever console is
  # last, and chalkos-serial-log@ copies chalkd's lines there.
  boot.kernelParams = [ "quiet" ];

  # The e2e tests read the screen with this font, which they find through CHALKLAB_CONSOLE_FONT. The
  # initrd loads it, so that the passphrase prompts use it too.
  console = {
    earlySetup = true;
    font = "${pkgs.kbd}/share/consolefonts/default8x16.psfu.gz";
  };

  # Asks for a password in the booted system, like a unit that needs one after the boot. It only
  # does so if the boot has the credential chalktest.ask. The console on tty1 answers, and the unit
  # logs the answer.
  systemd.services.chalktest-ask = {
    description = "Ask for a word as a unit that needs a password does";
    wantedBy = [ "multi-user.target" ];
    after = [ "chalkos-console.service" ];
    unitConfig.ConditionCredential = "chalktest.ask";
    path = [ config.systemd.package ];
    script = ''
      echo "answer $(systemd-ask-password --no-tty --timeout=0 --id=chalktest 'chalktest asks for a word')"
    '';
    serviceConfig.Type = "exec";
  };

  # Certificates last a year. This lets a test renew them by delivering config, even if they are not
  # due.
  systemd.services.chalkd.environment.CHALKD_TEST_RENEW_ON_APPLY_CONFIG = "1";
}

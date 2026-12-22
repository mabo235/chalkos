# The container platform, for tests and labs: an image that runs as an OCI container on its host's
# kernel, with systemd as PID 1 started by chalkd container-init.
#
# A container has no kernel, initrd, boot loader, udev or disk of its own. The image therefore does
# not build them, does not touch the host's kernel-wide state, and builds a runnable OCI image
# instead of a disk image; see container-image.nix. chalkd detects the platform by
# /etc/chalkos/cmdline and refuses what a container cannot do.
{
  config,
  lib,
  pkgs,
  ...
}:
let
  # Kernel-wide sysctls that chalkos's and NixOS's own modules set. In a container they belong to
  # the host's kernel, and a privileged container would change them. NixOS's defaults are removed
  # with a low priority, so that a value set elsewhere wins and the assertion below reports it.
  # chalkos's own and NixOS's poweroff command have no priority, so they must be forced.
  nixosDefaultSysctls = [
    # NixOS's config/sysctl.nix and system/boot/systemd.nix
    "kernel.kptr_restrict"
    "vm.max_map_count"
    "fs.inotify.max_user_instances"
    "fs.inotify.max_user_watches"
    "kernel.pid_max"
  ];
  forcedSysctls = [
    # base/appliance.nix
    "fs.protected_fifos"
    "fs.protected_regular"
    "kernel.panic"
    "kernel.panic_on_oops"
    # NixOS's system/boot/shutdown.nix
    "kernel.poweroff_cmd"
  ];
  global = lib.filter (k: !lib.hasPrefix "net." k && config.boot.kernel.sysctl.${k} != null) (
    lib.attrNames config.boot.kernel.sysctl
  );
in
{
  imports = [ ./container-image.nix ];

  boot.isContainer = true;
  # nixos-init and the /etc overlay only work in an initrd. The OCI image already contains the
  # finished /etc.
  system.nixos-init.enable = lib.mkForce false;
  system.etc.overlay.enable = lib.mkForce false;
  # The runtime mounts /, /run, /dev, /dev/shm and the volumes.
  fileSystems = lib.mkForce { };
  # Nodes resolve names with systemd-resolved and not with the host's resolv.conf.
  networking.useHostResolvConf = lib.mkForce false;

  # Turn off consoles, gettys and virtual terminals. /dev/console is the container's tty, and a
  # privileged container sees the host's terminals.
  chalkos.consoles = lib.mkForce [ "console" ];
  chalkos.console.enable = lib.mkForce false;
  console.enable = false;
  services.getty.enable = false;
  services.logind.settings.Login = {
    NAutoVTs = 0;
    ReserveVT = 0;
  };
  # The mounts of the host's debugfs, tracefs, configfs and fusectl.
  systemd.suppressedSystemUnits = [
    "sys-kernel-debug.mount"
    "sys-kernel-tracing.mount"
    "sys-kernel-config.mount"
    "sys-fs-fuse-connections.mount"
    # container-init mounts the node's machine ID from STATE over /etc/machine-id, so there is
    # nothing to commit.
    "systemd-machine-id-commit.service"
  ];
  # Waiting would never succeed: the runtime owns eth0, which networkd does not manage, and
  # containerlab adds the other links after the start.
  systemd.network.wait-online.enable = false;
  # NixOS's 00-nixos.conf makes /var/empty immutable. In the /var volume of a privileged container,
  # this keeps the runtime from removing the volume. tmpfiles applies the h lines of a path in the
  # order of the file names, so this later file clears the flag again.
  systemd.tmpfiles.settings.container."/var/empty".h.argument = "-i";
  # The runtime unmounts the container's file systems once systemd exits.
  systemd.shutdownRamfs.enable = false;
  # The kernel log and the watchdogs belong to the host.
  services.journald.settings.Journal.ReadKMsg = false;
  systemd.settings.Manager = {
    RuntimeWatchdogSec = "off";
    RebootWatchdogSec = "off";
    KExecWatchdogSec = "off";
  };
  # chrony must not set the host's clock or RTC. It still runs as a time server.
  services.chrony.extraFlags = [ "-x" ];
  services.chrony.enableRTCTrimming = false;

  # The container only owns the sysctls of its network namespace. container-init leaves only
  # /proc/sys/net writable, so systemd-sysctl's condition is changed to that path below.
  boot.kernel.sysctl =
    lib.genAttrs nixosDefaultSysctls (_: lib.mkOverride 900 null)
    // lib.genAttrs forcedSysctls (_: lib.mkForce null);
  # systemd and NixOS add more sysctl.d files. The core pattern and ASLR entropy belong to the host.
  # Of systemd's defaults, only the keys of the network namespace stay. container-image.nix fails
  # the build if any sysctl.d file has a key outside net.*.
  environment.etc."sysctl.d/50-coredump.conf".enable = false;
  environment.etc."sysctl.d/55-nixos-aslr-entropy.conf".enable = false;
  environment.etc."sysctl.d/50-default.conf".source = lib.mkForce (
    pkgs.runCommand "50-default.conf" { } ''
      grep -E '^-?net\.' ${config.systemd.package}/example/sysctl.d/50-default.conf > $out
    ''
  );
  systemd.services.systemd-sysctl.unitConfig.ConditionPathIsReadWrite = [
    ""
    "/proc/sys/net/"
  ];
  assertions = [
    {
      assertion = global == [ ];
      message = "the container platform sets net.* sysctls alone, which the container's network namespace owns; the others are its host's kernel's: set ${lib.concatStringsSep ", " global} on the host instead, or set them to null on this platform";
    }
  ];

  # Remove NixOS's stage-2 init, a bash script, because container-init starts systemd itself.
  system.systemBuilderCommands = lib.mkAfter ''
    rm $out/init
  '';
}

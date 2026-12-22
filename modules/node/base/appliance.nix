# The appliance base: no Nix, no switch-to-configuration and no shell on the node, a tmpfs root and
# a read-only /etc.
{
  config,
  lib,
  modulesPath,
  ...
}:
{
  imports = [
    "${modulesPath}/profiles/image-based-appliance.nix"
    "${modulesPath}/profiles/perlless.nix"
  ];

  system.image.id = lib.mkDefault "chalkos";
  system.stateVersion = "26.05";

  # The running system lives in tmpfs. Persistent data goes to /state and /var; see storage.nix.
  #
  # Programs only run from the store. Every writable file system is mounted noexec and nosuid, and
  # all except /dev also nodev. This includes the root, which has /tmp, /opt and, until the node is
  # installed, /var. The exec paths a flavor declares are the only exceptions; see exec-paths.nix.
  #
  # systemd mounts /run, /dev and /dev/shm before it reads fstab. systemd-remount-fs then mounts
  # them again with the options from fstab. Those are NixOS's options in boot.specialFileSystems,
  # which the systemd initrd does not read, plus noexec.
  fileSystems = {
    "/" = {
      fsType = "tmpfs";
      options = [
        "mode=0755"
        "nosuid"
        "nodev"
        "noexec"
      ];
    };
    "/run" = {
      device = "tmpfs";
      fsType = "tmpfs";
      options = [
        "nosuid"
        "nodev"
        "noexec"
        "strictatime"
        "mode=755"
        "size=${config.boot.runSize}"
      ];
    };
    "/dev" = {
      device = "devtmpfs";
      fsType = "devtmpfs";
      noCheck = true;
      options = [
        "nosuid"
        "noexec"
        "strictatime"
        "mode=755"
        "size=${config.boot.devSize}"
      ];
    };
    "/dev/shm" = {
      device = "tmpfs";
      fsType = "tmpfs";
      options = [
        "nosuid"
        "nodev"
        "noexec"
        "strictatime"
        "mode=1777"
        "size=${config.boot.devShmSize}"
      ];
    };
  };
  # In a sticky world-writable directory such as /tmp, a process may not open a FIFO or regular file
  # that another user owns. This prevents attacks with files planted there.
  boot.kernel.sysctl = {
    "fs.protected_fifos" = 2;
    "fs.protected_regular" = 2;
    # Reboot 10 seconds after a kernel panic or oops instead of hanging. The boot loader then counts
    # the failed boot, and an upgrade falls back to the previous image.
    "kernel.panic" = 10;
    "kernel.panic_on_oops" = 1;
  };

  # /etc is assembled from the image at boot and stays read-only. Users are fixed at build time.
  system.etc.overlay.mutable = false;
  services.userborn.static = true;
  # Nodes have no interactive logins, so no account needs a password or SSH key.
  users.allowNoPasswordLogin = true;

  # The firewall uses nftables. A reload only replaces its own table, so a flavor's tables stay.
  networking.nftables = {
    enable = true;
    flushRuleset = false;
  };
  # The netfilter modules that the firewall's rules use. Every image has them.
  chalkos.kernel.groups.firewall.directories = [
    "net/netfilter"
    "net/ipv4/netfilter"
    "net/ipv6/netfilter"
  ];
  chalkos.kernel.moduleGroups = [ "firewall" ];

  # Resolve names only through DNS. LLMNR is on by default and would answer queries for the node's
  # name on port 5355 of every link. Multicast DNS stays off as well.
  services.resolved.settings.Resolve = {
    LLMNR = false;
    MulticastDNS = false;
  };

  # Nodes have no shell. nixos-init sets up the system in the initrd in place of NixOS's activation
  # script in bash. The system is never activated again, because an upgrade boots another image.
  # These options are from nixpkgs's bashless profile. They are set one by one because the profile
  # also turns off the firewall.
  system.nixos-init.enable = true;
  system.activatable = false;
  # No /bin/sh, no shell in the system path or the initrd, and no /etc/shells.
  environment.shell.enable = false;
  programs.bash.enable = false;
  # /usr is read-only, so /usr/bin/env could not be created.
  environment.usrbinenv = null;
  # Each of these needs a bash script: the setuid wrappers, which no chalkos module declares, the
  # sleep hooks, the lingering of user sessions and LVM's resize helper.
  security.enableWrappers = false;
  powerManagement.enable = false;
  users.manageLingering = false;
  services.lvm.resizeHelper.enable = false;
}

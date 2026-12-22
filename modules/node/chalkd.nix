# chalkd, the node agent, and the unit that applies the node's identity and config at boot. An image
# built with a bootstrap CA has its certificate, and chalkd in maintenance mode then only accepts
# clients of that CA.
{
  chalkosLib,
  config,
  lib,
  pkgs,
  ...
}:
let
  inherit (pkgs.chalkos) chalkd;
  inherit (config.chalkos.maintenance) bootstrapCA;
  # Whether /dev/console, the last of the kernel's consoles, is the terminal that the console runs
  # on: tty1, or tty0, the foreground terminal. If the console runs there, chalkd does not write to
  # /dev/console, and the console shows the fingerprint and addresses.
  consoleLast =
    lib.elem (lib.head (lib.splitString "," (lib.last config.chalkos.consoles))) [
      "tty0"
      "tty1"
    ]
    && config.chalkos.console.enable;
  output = if consoleLast then "journal" else "journal+console";
in
{
  options.chalkos.maintenance.bootstrapCA = lib.mkOption {
    type = lib.types.nullOr lib.types.path;
    default = null;
    description = ''
      The bootstrap CA the image carries, from which chalkd in maintenance mode accepts client
      certificates; null accepts any client until the node is installed. mkImage and mkInstaller
      set it, in every image and the installer, from their
      [`bootstrapCA`](mkimages.md#bootstrapca) argument, which describes the file; the image's
      build refuses a file that holds a private key.
    '';
  };

  config = {
    systemd.services.chalkos-config = {
      description = "Apply the node's config";
      wantedBy = [ "sysinit.target" ];
      # The initrd has already mounted STATE. networkd and every service that reads a credential
      # start later.
      after = [ "local-fs.target" ];
      before = [
        "sysinit.target"
        "network-pre.target"
        "systemd-networkd.service"
      ];
      wants = [ "network-pre.target" ];
      unitConfig.DefaultDependencies = false;
      serviceConfig = chalkosLib.sandbox.noExec // {
        Type = "oneshot";
        RemainAfterExit = true;
        ExecStart = "${lib.getExe chalkd} load-config";
      };
    };

    systemd.services.chalkd = {
      description = "chalkos node agent";
      wantedBy = [ "multi-user.target" ];
      after = [
        "network.target"
        "chalkos-config.service"
        # Install enrolls TPM2 keyslots. Only order after tpm2.target: requiring it would wait for a
        # TPM on nodes that have none.
        "tpm2.target"
      ];
      # Always restart: chalkd is the only way to reach the node.
      startLimitIntervalSec = 0;
      # Tools for Install, ApplyConfig and ResetVolume. repart formats with the mkfs tools, and with
      # dosfstools for the ESP of a disk that the installer partitions.
      path = [
        config.systemd.package
        pkgs.cryptsetup
        pkgs.util-linux
        pkgs.dosfstools
        pkgs.e2fsprogs
        pkgs.xfsprogs
        pkgs.btrfs-progs
        pkgs.efibootmgr
      ];
      serviceConfig = {
        ExecStart = "${lib.getExe chalkd} serve";
        Restart = "always";
        RestartSec = 5;
        # When it stops, chalkd waits up to 60 seconds for running calls and changes to finish.
        TimeoutStopSec = 90;
        # In maintenance mode the fingerprint and addresses must be visible on a console:
        # /dev/console, the serial ports that chalkos-serial-log@ copies them to, or the console on
        # the screen.
        StandardOutput = output;
        StandardError = output;

        # chalkd mounts volumes that the host must see, writes efivars and sets the host name. It
        # therefore cannot have its own mount or UTS namespace, which rules out ProtectSystem,
        # PrivateTmp, PrivateDevices, ProtectHostname and similar options. ProtectKernelLogs and
        # NoExecPaths stay off too, because they create a mount namespace that hides chalkd's mounts
        # from the host.
        NoNewPrivileges = true;
        # cryptsetup and systemd-cryptenroll use the kernel crypto API through AF_ALG. Tools that
        # chalkd runs, such as networkctl and udevadm, use AF_NETLINK.
        RestrictAddressFamilies = [
          "AF_UNIX"
          "AF_INET"
          "AF_INET6"
          "AF_NETLINK"
          "AF_ALG"
        ];
        LockPersonality = true;
        RestrictRealtime = true;
        SystemCallArchitectures = "native";
        ProtectClock = true;
      };
    };

    # Before a node boots this image, the chalkd of its running image checks config for it with this
    # image's own checker. It finds the checker at sw/bin/chalkd of this image's system and runs
    # `chalkd check`.
    environment.systemPackages = [ chalkd ];

    networking.firewall.allowedTCPPorts = [ 50000 ];

    # The file may only contain the Bootstrap CA's certificates. chalkd checks it when reading it at
    # boot. The same check here fails the build for a file that chalkd would refuse, such as a leaf
    # or a key.
    environment.etc."chalkos/bootstrap-ca.pem" = lib.mkIf (bootstrapCA != null) {
      source =
        pkgs.runCommand "bootstrap-ca.pem"
          {
            nativeBuildInputs = [ pkgs.buildPackages.chalkos.chalkd ];
          }
          ''
            chalkd bootstrap-ca check ${bootstrapCA}
            cp ${bootstrapCA} $out
          '';
    };
  };
}

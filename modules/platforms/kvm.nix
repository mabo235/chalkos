# Virtual machines under KVM, such as with QEMU, libvirt and Proxmox. The base module groups already
# include virtio. The only kernel console is the first serial port, which hypervisors show. The QEMU
# guest agent answers the host.
{
  chalkosLib,
  config,
  lib,
  pkgs,
  ...
}:
{
  chalkos.consoles = lib.mkDefault [ "${import ../node/serial-port.nix pkgs},115200" ];

  # The store and STATE are on virtio disks, so the initrd needs their drivers before it can mount
  # them. The disks use virtio-blk, or virtio-scsi as on Proxmox. The initrd needs no network, so it
  # gets no NIC driver.
  boot.initrd.availableKernelModules = [
    "virtio_pci"
    "virtio_blk"
    "virtio_scsi"
  ];

  # The agent starts when the host offers its channel, and only under KVM.
  services.qemuGuest.enable = true;
  systemd.services.qemu-guest-agent = {
    unitConfig.ConditionVirtualization = "kvm";
    # The agent needs no capabilities. It opens its device as root. For a shutdown it asks systemd
    # over its socket, and systemd powers off the node.
    #
    # The agent shuts down the node with /sbin/poweroff, halt, reboot or shutdown. The unit gets
    # these from systemd's package, in its own read-only tmpfs on /sbin. The tmpfs is needed because
    # in an image with links below /usr, /sbin leads to the read-only /usr/sbin, where no mount
    # point can be created.
    #
    # Only programs from the store may run. Each program below /sbin is therefore a separate bind
    # mount from the store, which keeps the store's exec flag.
    serviceConfig = chalkosLib.sandbox.noExec // {
      CapabilityBoundingSet = [ "" ];
      TemporaryFileSystem = "/sbin:ro";
      BindReadOnlyPaths = map (b: "${config.systemd.package}/bin/${b}:/sbin/${b}") [
        "poweroff"
        "halt"
        "reboot"
        "shutdown"
      ];
      # The host may ask the agent about the node and shut it down. By default the agent would also
      # run commands and read and write files on the node, so allow only these calls.
      ExecStart = lib.mkForce "${config.services.qemuGuest.package}/bin/qemu-ga --statedir /run/qemu-ga --allow-rpcs=${
        lib.concatStringsSep "," [
          "guest-sync-delimited"
          "guest-sync"
          "guest-ping"
          "guest-info"
          "guest-get-osinfo"
          "guest-get-host-name"
          "guest-get-time"
          "guest-get-timezone"
          "guest-network-get-interfaces"
          "guest-shutdown"
        ]
      }";
    };
  };
}

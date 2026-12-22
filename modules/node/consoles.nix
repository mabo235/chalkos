# The kernel's consoles. The kernel, the initrd and systemd write to them, and systemd asks for
# passphrases there.
#
# The last one is /dev/console. If that is a virtual terminal, chalkos-serial-log@ copies chalkd's
# lines from the journal to each serial port of the list.
{
  chalkosLib,
  config,
  lib,
  pkgs,
  ...
}:
let
  parameters = map (c: "console=${c}") config.chalkos.consoles;
  serialPort = import ./serial-port.nix pkgs;
  devices = map (c: lib.head (lib.splitString "," c)) config.chalkos.consoles;
  # The entries for a serial port, such as ttyS0, ttyAMA0 or ttyUSB0, or a hypervisor console, such
  # as hvc0. Other entries, such as uart8250,mmio32,0xfe215040, have no device file and only get the
  # kernel's messages.
  serialPorts = lib.filter (d: builtins.match "(tty[A-Za-z]+|hvc)[0-9]+" d != null) devices;
  terminalLast = builtins.match "tty[0-9]+" (lib.last devices) != null;
  instances = lib.optionals terminalLast (map (p: "chalkos-serial-log@${p}.service") serialPorts);
in
{
  options.chalkos.consoles = lib.mkOption {
    # With uniq, a second plain definition fails the build, so the lists of a platform and an image
    # are never merged. A module can still override a list set with mkDefault.
    type = lib.types.uniq (
      lib.types.nonEmptyListOf (lib.types.strMatching "[A-Za-z0-9]+(,[A-Za-z0-9]+)*")
    );
    default = [
      "${serialPort},115200"
      "tty0"
    ];
    defaultText = lib.literalMD "`[ \"ttyS0,115200\" \"tty0\" ]`, on arm64 `[ \"ttyAMA0,115200\" \"tty0\" ]`";
    example = [
      "tty0"
      "ttyS1,115200"
    ];
    description = ''
      The kernel's consoles in order, each as the kernel's `console=` takes it, such as
      `ttyS0,115200` for the first serial port at 115200 baud or `tty0` for the screen. The
      kernel prints on every one, and systemd asks for each passphrase and recovery key on every
      one, so any of them can answer. An image whose modules set the list twice fails to build,
      unless one of them uses `lib.mkDefault` or `lib.mkForce`.

      The last entry becomes `/dev/console`, where systemd's boot status, the emergency messages and
      chalkd's lines (its fingerprint and addresses among them) appear. While it is `tty0` or
      `tty1` and the console runs on tty1, chalkd keeps off `/dev/console` and the console shows
      the fingerprint and addresses. While it is a virtual terminal, `chalkos-serial-log@` copies
      chalkd's lines from the journal to every serial port of the list (`ttyS0`, `ttyAMA0`,
      `ttyUSB0`, `hvc0`, …), so a BMC's serial-over-LAN shows them. An entry of another form,
      such as `uart8250,mmio32,0xfe215040`, gets only the kernel's messages. No entry gets a login
      prompt: no account logs in on a node.

      The `metal` platform, a platform of your own and the installer put the screen last; `kvm`
      has the first serial port alone. Where people watch a BMC's serial-over-LAN, put that port
      last, such as `[ "tty0" "ttyS0,115200" ]`, so the boot's status and the emergency messages
      appear there too.
    '';
  };

  config = {
    boot.kernelParams = parameters;
    assertions = [
      {
        assertion = lib.filter (lib.hasPrefix "console=") config.boot.kernelParams == parameters;
        message = "boot.kernelParams holds console= entries of its own; set the kernel's consoles in chalkos.consoles, whose last entry is /dev/console";
      }
    ];

    # Nobody logs in to a node, so no serial port gets a getty. systemd's getty generator would
    # start one on each serial console= and each hypervisor console, so mask it.
    systemd.generators.systemd-getty-generator = "/dev/null";

    # chalkd's lines go to /dev/console, or only to the journal while the console runs on the
    # screen. If /dev/console is a virtual terminal, journalctl copies them to each serial port of
    # the list, so that a BMC's serial-over-LAN shows them. The first start copies from the
    # beginning of the boot. A restart continues at the saved cursor, so no line is repeated.
    #
    # The unit only runs on a port that exists and has a UART. On x86, the 8250 driver registers
    # ttyS0 even without a UART, with type 0 (unknown). QEMU's 16550 has type 4. grep only succeeds
    # if the type is not 0.
    systemd.targets.multi-user.wants = instances;
    systemd.services."chalkos-serial-log@" = lib.mkIf (instances != [ ]) (
      lib.mkMerge [
        {
          unitConfig.ConditionPathExists = "/sys/class/tty/%i";
          serviceConfig.ExecCondition = "${lib.getExe pkgs.gnugrep} -qsvx 0 /sys/class/tty/%i/type";
        }
        {
          description = "chalkd's lines on the serial console %i";
          # It follows chalkd for as long as the node runs, so systemd must never stop restarting
          # it.
          startLimitIntervalSec = 0;
          # Turn off journalctl's colours. Without TERM, systemd would ask the terminal for its type
          # with an escape sequence, which would show on the port.
          environment = {
            SYSTEMD_COLORS = "0";
            TERM = "dumb";
          };
          # The unit runs as root because root owns the journal's files. It only writes its cursor.
          serviceConfig = chalkosLib.sandbox.rootNoCaps // {
            ExecStart = lib.concatStringsSep " " [
              "${config.systemd.package}/bin/journalctl"
              "--follow"
              "--boot"
              "--lines=all"
              "--no-pager"
              "--output=cat"
              "--cursor-file=/run/chalkos-serial-log/%i.cursor"
              "_SYSTEMD_UNIT=chalkd.service"
            ];
            Restart = "always";
            # journalctl ends when the port hangs up. Start it again soon.
            RestartSec = 1;
            RestartSteps = 3;
            RestartMaxDelaySec = 5;
            RuntimeDirectory = "chalkos-serial-log";
            RuntimeDirectoryPreserve = true;
            StandardInput = "null";
            StandardOutput = "tty";
            StandardError = "journal";
            TTYPath = "/dev/%i";
            TTYReset = false;
            TTYVHangup = false;
            TTYVTDisallocate = false;
          };
        }
      ]
    );
  };
}

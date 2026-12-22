# The console on the machine's screen, for a node that chalkctl cannot reach.
# chalkos-console.service runs it on tty1 in place of the getty. chalkd serves the node API to it on
# a local socket and lets it act on the node as these options allow.
{
  chalkosLib,
  config,
  lib,
  pkgs,
  ...
}:
let
  cfg = config.chalkos.console;
in
{
  options.chalkos.console = {
    enable = lib.mkOption {
      type = lib.types.bool;
      default = true;
      description = ''
        Whether the console runs on the machine's screen, tty1, in place of a login prompt.
        chalkd serves it, chalkos-console, through the socket `/run/chalkd/console.sock`, which
        root alone reaches, without TLS. The console holds no certificate: it calls what the API
        reference says the console may call.
      '';
    };
    actions.enable = lib.mkOption {
      type = lib.types.bool;
      default = true;
      description = ''
        Whether the console may reboot and shut down the node, roll back its image and its
        config, clear its fence, and run the image's diagnostics of operators. Anyone at the machine's keyboard
        can use them; chalkd refuses them on the console's socket when this is false, and the
        console runs the diagnostics of readers alone.
      '';
    };
  };

  config = lib.mkIf cfg.enable {
    systemd.services.chalkd.environment = {
      CHALKD_CONSOLE = "1";
      CHALKD_CONSOLE_ACTIONS = if cfg.actions.enable then "1" else "0";
    };
    # The kernel only prints emergencies on its consoles, so that its messages do not overwrite the
    # console on tty1. A panic or an oops raises the level and still appears. The serial console
    # ttyS0 also gets only emergencies. The journal has every message.
    boot.kernel.sysctl."kernel.printk" = "1 4 1 7";
    # The console starts on tty1 once chalkd serves and the volumes' passphrase prompts, which
    # appear before cryptsetup.target, are answered. It replaces a getty that was useless, because
    # no account can log in on a chalkos image.
    systemd.services.chalkos-console = {
      description = "Console on the machine's screen";
      wantedBy = [ "multi-user.target" ];
      after = [
        "chalkd.service"
        "cryptsetup.target"
        "systemd-user-sessions.service"
        "getty-pre.target"
      ];
      before = [ "getty.target" ];
      # Always restart, because nothing else uses the screen. If the console keeps failing, the
      # delay between restarts grows to 30 seconds.
      startLimitIntervalSec = 0;
      environment = {
        TERM = "linux";
        CHALKOS_CONSOLE_ACTIONS = if cfg.actions.enable then "1" else "0";
      };
      # The console talks to the sockets of chalkd and systemd, runs journalctl and systemctl, and
      # reads /proc. It also answers systemd's password requests, with inotify on
      # /run/systemd/ask-password and a datagram to the socket of each request. It runs as root to
      # access the journal's files, tty1 and those sockets, which systemd creates with mode 0600 for
      # root. The asking process only accepts answers from root and its own user. The console writes
      # no files.
      serviceConfig = chalkosLib.sandbox.rootNoCaps // {
        ExecStart = lib.getExe pkgs.chalkos.chalkos-console;
        Restart = "always";
        RestartSec = 1;
        RestartSteps = 5;
        RestartMaxDelaySec = 30;
        TTYPath = "/dev/tty1";
        TTYReset = true;
        TTYVHangup = true;
        # Clear tty1 when the console stops.
        TTYVTDisallocate = true;
        StandardInput = "tty";
        StandardOutput = "tty";
        StandardError = "journal";
      };
    };
    systemd.services."getty@tty1".enable = false;
    systemd.services."autovt@tty1".enable = false;
  };
}

# Bare metal: the base module groups, with the first serial port and the screen as the kernel's
# consoles.
#
# The screen is last, so it is /dev/console. A machine without a serial port then shows the boot's
# status and the emergency messages. Passphrase prompts appear on both consoles. If people watch a
# machine through its BMC's serial-over-LAN, put that port last with chalkos.consoles.
{ lib, pkgs, ... }:
{
  chalkos.consoles = lib.mkDefault [
    "${import ../node/serial-port.nix pkgs},115200"
    "tty0"
  ];
}

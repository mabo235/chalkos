# The kernel's name for the first serial port: arm64 servers and VMs have a PL011, x86-64 a 16550.
pkgs: if pkgs.stdenv.hostPlatform.isAarch64 then "ttyAMA0" else "ttyS0"

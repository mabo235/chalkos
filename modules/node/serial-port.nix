# The kernel's name for the first serial port: a PL011 on arm64 servers and VMs, a 16550 on x86-64.
pkgs: if pkgs.stdenv.hostPlatform.isAarch64 then "ttyAMA0" else "ttyS0"

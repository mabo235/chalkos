# Test-only, for the module policy step of TestUpgrade. The test attaches a disk with the serial
# chalktest-module that contains a kernel module from outside the image. The credential
# chalktest.module has the module's size in bytes.
#
# chalktest-module-load copies the module to /run and tries to load it as host root. On the first
# serial port it reports whether the kernel refused it and whether IPE's audit record says so.
{ pkgs, ... }:
{
  systemd.services.chalktest-module-load = {
    description = "Load the kernel module of the test's disk, as host root";
    wantedBy = [ "multi-user.target" ];
    unitConfig.ConditionCredential = "chalktest.module";
    path = [
      pkgs.coreutils
      pkgs.gnugrep
      pkgs.kmod
      pkgs.systemd
    ];
    serviceConfig = {
      Type = "oneshot";
      ImportCredential = "chalktest.module";
    };
    script = ''
      fact() { echo "CHALKTEST $*" | dd of=/dev/ttyS0 oflag=noctty status=none 2>/dev/null || true; }
      disk=/dev/disk/by-id/virtio-chalktest-module
      for _ in $(seq 60); do
        [ -e "$disk" ] && break
        sleep 1
      done
      size=$(systemd-creds cat chalktest.module)
      ko=/run/chalktest-outside.ko
      head -c "$size" "$disk" >"$ko"
      if out=$(insmod "$ko" 2>&1); then
        fact module_outside=loaded
        rmmod chalkos_e2e_outside || true
        exit 0
      fi
      echo "insmod: $out"
      # The kernel logs the denial as an audit record, which may reach the journal after insmod
      # returns. Follow the journal for up to a minute until it appears.
      if timeout 60 journalctl -b -f -n all -q -o cat _TRANSPORT=audit \
          | grep -m1 -F "path=\"$ko\"" | grep -q 'rule="DEFAULT op=KMODULE action=DENY"'; then
        ipe=1
      else
        ipe=0
      fi
      case $out in
        *"Permission denied"*) fact module_outside=refused module_outside_ipe=$ipe ;;
        *) fact "module_outside=failed-otherwise module_outside_ipe=$ipe" ;;
      esac
    '';
  };
}

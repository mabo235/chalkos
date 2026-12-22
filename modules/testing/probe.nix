# Test-only: once the system is up, prints "CHALKTEST key=value" facts to the journal and to the
# first serial port. chalklab tests use them to check a node without shell access. This works no
# matter which kernel console is the last one.
{ lib, pkgs, ... }:
let
  probe = pkgs.writeShellApplication {
    name = "chalktest-probe";
    runtimeInputs = with pkgs; [
      coreutils
      util-linux
      cryptsetup
      gnugrep
      gawk
      jq
      systemd
    ];
    text = ''
      # The tests read the facts on the first serial port. Write with dd, a child process, and not
      # with a shell redirect. systemd makes the shell a session leader, so a port it opens would
      # become its controlling terminal. When the shell exits, the port would then be hung up for
      # chalkd too.
      #
      # The write blocks while chalkos-serial-log fills the port, so no fact is lost. QEMU's port
      # always has carrier. On a port without a UART the write fails, which the probe ignores.
      fact() {
        echo "CHALKTEST $1=$2"
        echo "CHALKTEST $1=$2" | dd of=/dev/ttyS0 oflag=noctty status=none 2>/dev/null || true
      }

      count_boots() {
        local file=$1 n=0
        if [[ -f $file ]]; then n=$(cat "$file"); fi
        n=$((n + 1))
        mkdir -p "$(dirname "$file")"
        echo "$n" > "$file"
        echo "$n"
      }

      # The boot only wants volumes other than VAR and does not wait for them, so they may still be
      # opening.
      wait_for() {
        for _ in $(seq 120); do
          if "$@"; then return 0; fi
          sleep 0.5
        done
        return 1
      }

      # The number of LUKS keyslots: the TPM2 slot and, if Install enrolled one, the fallback.
      keyslots() {
        cryptsetup luksDump "$1" 2>/dev/null | grep -cE '^  [0-9]+: luks2' || true
      }

      storage=/state/storage
      # The partition of a volume: VAR on the boot disk, the others by the PARTUUID that repart
      # reported.
      partition() {
        local vol=$1 disk uuid
        if [[ $vol == var ]]; then
          echo /dev/disk/chalk-boot/var
          return
        fi
        disk=$(jq -r --arg v "$vol" '.volumes[$v].disk' "$storage/storage.json")
        uuid=$(jq -r --arg d "$disk" --arg v "$vol" '.disks[$d].partitions[$v] // empty' "$storage/disks.json")
        if [[ -n $uuid ]]; then echo "/dev/disk/by-partuuid/$uuid"; fi
      }

      fact root_fstype "$(findmnt -n -o FSTYPE /)"
      # The mount's options nosuid, nodev and noexec in alphabetical order, such as
      # nodev,noexec,nosuid.
      flags() {
        findmnt -n -o OPTIONS "$1" | tr ',' '\n' | grep -xE 'nosuid|nodev|noexec' | sort | paste -sd, - || true
      }
      fact root_flags "$(flags /)"
      fact run_flags "$(flags /run)"
      fact dev_flags "$(flags /dev)"
      fact devshm_flags "$(flags /dev/shm)"
      # Match the whole option, so that errors=remount-ro does not count as read-only.
      fact etc_ro "$(findmnt -n -o OPTIONS /etc | tr ',' '\n' | grep -cx ro || true)"
      fact usr_verity "$(veritysetup status usr 2>/dev/null | awk '$1 == "status:" {print $2}' || true)"
      # The label of the store's partition contains the root hash of the store that the node booted.
      store=$(veritysetup status usr 2>/dev/null | awk '$1 == "data" && $2 == "device:" {print $3}' || true)
      fact store_label "$(if [[ -n $store ]]; then lsblk -no PARTLABEL "$store"; fi)"
      # The partition number shows the slot: 3 is slot A's store, 5 is slot B's.
      fact store_partition "$(if [[ -n $store ]]; then lsblk -no PARTN "$store"; fi)"
      sb=/sys/firmware/efi/efivars/SecureBoot-8be4df61-93ca-11d2-aa0d-00e098032b8c
      fact secureboot "$(od -An -t u1 -j4 -N1 "$sb" 2>/dev/null | tr -d ' ' || true)"
      fact slot_b_empty "$(lsblk -rno PARTLABEL | grep -c '^_empty$' || true)"

      fact state_fstype "$(findmnt -n -o FSTYPE /state || true)"
      fact state_flags "$(flags /state)"
      fact state_tpm2 "$(cryptsetup luksDump /dev/disk/chalk-boot/state 2>/dev/null | grep -c systemd-tpm2 || true)"
      fact state_keyslots "$(keyslots /dev/disk/chalk-boot/state)"
      if mountpoint -q /state; then fact state_boots "$(count_boots /state/chalktest/boots)"; fi

      if [[ -f $storage/storage.json ]]; then
        for vol in $(jq -r '.volumes | keys[]' "$storage/storage.json"); do
          key=''${vol//-/_}
          part=$(partition "$vol")
          if [[ -z $part ]]; then
            fact "''${key}_missing" 1
            continue
          fi
          wait_for test -b "$part" || true
          fact "''${key}_tpm2" "$(cryptsetup luksDump "$part" 2>/dev/null | grep -c systemd-tpm2 || true)"
          fact "''${key}_keyslots" "$(keyslots "$part")"
          fact "''${key}_size" "$(lsblk -bdno SIZE "$part" 2>/dev/null || true)"
          fact "''${key}_disk" "$(lsblk -no PKNAME "$part" 2>/dev/null || true)"
          dev=$part
          if cryptsetup isLuks "$part" 2>/dev/null; then dev=/dev/mapper/$vol; fi
          mountpoint=$(jq -r --arg v "$vol" '.volumes[$v].mountPoint // empty' "$storage/storage.json")
          if [[ -n $mountpoint ]]; then
            wait_for mountpoint -q "$mountpoint" || true
            fact "''${key}_fstype" "$(findmnt -n -o FSTYPE "$mountpoint" || true)"
            fact "''${key}_flags" "$(flags "$mountpoint")"
            if mountpoint -q "$mountpoint"; then fact "''${key}_boots" "$(count_boots "$mountpoint/.chalktest-boots")"; fi
          else
            wait_for test -b "$dev" || true
            fact "''${key}_block" "$(if [[ -b $dev ]]; then echo 1; else echo 0; fi)"
            fact "''${key}_mounted" "$(findmnt -n -S "$dev" | wc -l)"
          fi
        done
      fi
      # The console starts on tty1 once chalkd runs, without restarts. The getty it replaces never
      # starts.
      wait_for systemctl is-active --quiet chalkos-console.service || true
      fact console_active "$(systemctl is-active chalkos-console.service || true)"
      fact getty_tty1 "$(systemctl is-active getty@tty1.service || true)"
      fact console_restarts "$(systemctl show -p NRestarts --value chalkos-console.service || true)"
      # systemd-vconsole-setup loads the keymap and the font without a shell, in the initrd and
      # again in the system. The journal has the messages of both runs.
      fact vconsole_active "$(systemctl is-active systemd-vconsole-setup.service || true)"
      fact vconsole_warnings "$(journalctl -b -q -p warning -u systemd-vconsole-setup.service | wc -l)"
      # Tests may hard-reset the VM right after "done", which would drop unflushed counters.
      sync
      fact "done" 1
    '';
  };
in
{
  systemd.services.chalktest-probe = {
    description = "Report chalkos boot facts on the serial port for chalklab tests";
    wantedBy = [ "multi-user.target" ];
    after = [ "local-fs.target" ];
    serviceConfig = {
      Type = "oneshot";
      ExecStart = lib.getExe probe;
      StandardOutput = "journal";
    };
  };
}

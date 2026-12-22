# Checks the partition table, EFI binaries, store and A/B layout of the finished arm64 disks. The
# checks need an arm64 builder.
{ pkgs, images }:
let
  types = pkgs.lib.importJSON ../../pkg/arch/gpt-types.json;
  firmware = pkgs.chalkos.raspberry-pi-4-firmware;
  board = images.raspberry-pi-4-installer;
  bootmedia = pkgs.chalkos.buildGoProgram {
    pname = "bootmedia";
    paths = pkgs.chalkos.treeGoPaths;
    subPackages = [ "test/bootmedia" ];
  };
  # The script calls check <image directory> <platform>. An installer has no platform: pass "".
  mediaCheck =
    name: script:
    pkgs.runCommand "chalkos-${name}"
      {
        nativeBuildInputs = [
          bootmedia
          pkgs.jq
          pkgs.mtools
          pkgs.util-linux
        ];
      }
      ''
        check() {
          local dir=$1 platform=$2
          sfdisk --json "$dir"/*.raw | jq -e --argjson types '${builtins.toJSON types}' \
            --slurpfile report "$dir/repart-output.json" '
            .partitiontable as $gpt | $report[0] as $parts |
            $gpt.label == "gpt" and ($gpt.partitions | length) == 3 and
            [$parts[].type] == ["esp", "usr-arm64-verity", "usr-arm64"] and
            all(range(3); . as $i | $gpt.partitions[$i] as $p | $parts[$i] as $r |
                $p.type == $types[$r.type] and ($p.uuid | ascii_downcase) == ($r.uuid | ascii_downcase) and
                $p.start * $gpt.sectorsize == $r.offset and $p.size * $gpt.sectorsize == $r.raw_size)
          ' >/dev/null
          bootmedia "$dir" arm64 "$platform"
          if [[ -n "$platform" ]]; then
            for slot in a b; do
              grep -qx 'Type=usr-arm64' "$dir"/repart.d/*-store-"$slot".conf
              grep -qx 'Type=usr-arm64-verity' "$dir"/repart.d/*-store-verity-"$slot".conf
            done
            grep -qx 'Encrypt=tpm2' "$dir"/repart.d/50-state.conf
          fi
        }
        ${script}
        touch $out
      '';
in
{
  arm64-images = mediaCheck "arm64-images" ''
    check ${images.installer} ""
    check ${images.metal} metal
    check ${images.kvm} kvm
  '';

  raspberry-pi = mediaCheck "raspberry-pi" ''
    # Copies the files of a raw image's ESP to a directory.
    esp() {
      local offset
      offset=$(jq -er '.[] | select(.type == "esp") | .offset' "$1/repart-output.json")
      mkdir "$2"
      mcopy -s -i "$(echo "$1"/*.raw)@@$offset" ::/ "$2/"
    }
    check ${board} ""
    check ${images.raspberry-pi-4} raspberry-pi-4

    # The board loads its firmware from the ESP. PIBOOT has a second copy, which the installer
    # writes to the node's disk. Apart from the firmware, the ESP must equal that of the installer
    # it was made from.
    cmp ${board.installer}/metadata.json ${board}/metadata.json
    esp ${board.installer} installer
    esp ${board} board
    diff -r ${firmware} board/PIBOOT
    for file in ${pkgs.lib.escapeShellArgs firmware.files}; do
      cmp "${firmware}/$file" "board/$file"
      rm "board/$file"
    done
    rm -r board/PIBOOT
    find board -mindepth 1 -type d -empty -delete
    diff -r installer board
  '';
}

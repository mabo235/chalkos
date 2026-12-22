# pkgs.chalkos.raspberryPi4Installer: an arm64 installer with the board's drivers as a raw image
# that a Raspberry Pi 4 Model B boots. The board has no UEFI of its own and loads it from the root
# of the ESP, so the image is the installer's with the board's firmware added there. A second copy
# in PIBOOT stays as it is while UEFI saves its settings in the first, and the installer writes it
# to the node's disk. The partitions and the store are the installer's own, so both images have the
# same root hash. The directory has the layout chalkbuild sign reads. It has no ISO, as the board
# boots none.
{
  jq,
  lib,
  mtools,
  raspberry-pi-4-firmware,
  runCommand,
}:
installer:
runCommand "chalkos-raspberry-pi-4-installer"
  {
    nativeBuildInputs = [
      jq
      mtools
    ];
    # The installer before the firmware was added, for the raspberry-pi check.
    passthru = { inherit installer; };
  }
  ''
    mkdir $out
    cp ${installer}/{metadata,repart-output}.json $out/
    raw=$out/chalkos-raspberry-pi-4-installer.raw
    cp --sparse=always ${installer}/*.raw "$raw"
    chmod u+w "$raw"
    offset=$(jq -er '.[] | select(.type == "esp") | .offset' $out/repart-output.json)

    # The same image on every machine: mtools takes the times of the files it writes from
    # SOURCE_DATE_EPOCH, and each file is copied by itself in the order of the names, as mcopy -s
    # takes a directory's files in the order the build machine's file system lists them.
    cd ${raspberry-pi-4-firmware}
    export LC_ALL=C
    copy() {
      local target=$1 path
      shift
      for path in $(printf '%s\n' "$@" | sort); do
        if [[ -d $path ]]; then
          mmd -i "$raw@@$offset" "$target/$path"
        else
          mcopy -i "$raw@@$offset" "$path" "$target/$path"
        fi
      done
    }
    mmd -i "$raw@@$offset" ::/PIBOOT
    copy ::/PIBOOT $(find . -mindepth 1 -printf '%P\n')
    copy :: ${
      lib.escapeShellArgs (
        lib.unique (lib.remove "." (map dirOf raspberry-pi-4-firmware.files))
        ++ raspberry-pi-4-firmware.files
      )
    }
  ''

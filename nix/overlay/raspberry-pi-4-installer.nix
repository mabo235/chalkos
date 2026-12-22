# pkgs.chalkos.raspberryPi4Installer: makes a raw image that a Raspberry Pi 4 Model B can boot from
# an arm64 installer that has the board's drivers.
#
# The board has no built-in UEFI and loads it from the root of the ESP. The image is therefore the
# installer's with the board's firmware added there. UEFI saves its settings in those files, so
# PIBOOT has a second copy that stays unchanged. The installer writes that copy to the node's disk.
#
# The partitions and the store do not change, so both images have the same root hash. The directory
# has the layout that chalkbuild sign reads. It has no ISO, because the board cannot boot one.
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
    # The installer without the firmware, for the raspberry-pi check.
    passthru = { inherit installer; };
  }
  ''
    mkdir $out
    cp ${installer}/{metadata,repart-output}.json $out/
    raw=$out/chalkos-raspberry-pi-4-installer.raw
    cp --sparse=always ${installer}/*.raw "$raw"
    chmod u+w "$raw"
    offset=$(jq -er '.[] | select(.type == "esp") | .offset' $out/repart-output.json)

    # Make the image the same on every build machine. mtools takes the times of the files it writes
    # from SOURCE_DATE_EPOCH. Copy the files one by one in name order, because mcopy -s uses the
    # order in which the build machine's file system lists them.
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

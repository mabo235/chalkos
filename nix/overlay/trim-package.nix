# pkgs.chalkos.trimPackage: a copy of part of a package, for an image that has no shell and only
# what it runs. The arguments:
#
# - keep: the programs to copy, by name in from's bin, or by store path for other packages. null
#   copies all of from.
# - libs: the libraries to copy from from's lib; globs are allowed.
# - drop: paths to remove from the copy, such as bin/fsck.btrfs.
# - dropScripts: removes every program in bin that starts with #!, and the links to them.
# - relink: a list of { from; to; }. In the run paths of programs and libraries, each from is
#   replaced by its to. The lib of the original is always replaced by that of the copy.
# - fix: commands that run last, in the copy.
# - pname: the copy's name; the default is from's. The version and meta are also from's.
#
# The only output is out. It must not reference from or a package that relink replaces, so that the
# original never gets into the image. The build fails if a pattern in libs matches nothing, or if a
# program or library needs a library that is not on its run path.
{
  lib,
  runCommand,
  patchelf,
  removeReferencesTo,
}:
{
  from,
  pname ? lib.getName from,
  keep ? null,
  drop ? [ ],
  dropScripts ? false,
  libs ? [ ],
  relink ? [ ],
  fix ? "",
}:
runCommand "${pname}-${from.version}"
  {
    inherit pname;
    inherit (from) version;
    # The copy only has the output out, but the original's meta may also list man for the system
    # path.
    meta = (from.meta or { }) // {
      outputsToInstall = [ "out" ];
    };
    nativeBuildInputs = [
      patchelf
      removeReferencesTo
    ];
    disallowedReferences = [ from ] ++ map (r: r.from) relink;
    programs = keep;
    inherit libs drop;
  }
  (
    (
      if keep == null then
        ''
          cp -a ${from} $out
        ''
      else
        ''
          mkdir -p $out/bin
          for p in $programs; do
            case $p in
              /*) cp "$p" $out/bin/ ;;
              *) cp ${from}/bin/"$p" $out/bin/ ;;
            esac
          done
        ''
    )
    # stdenv sets nullglob, which silently drops a pattern without a match. failglob makes it an
    # error. The patterns match in from's lib.
    + lib.optionalString (libs != [ ]) ''
      mkdir -p $out/lib
      (
        cd ${from}/lib
        shopt -s failglob
        cp -P $libs $out/lib/
      )
    ''
    + ''
      chmod -R u+w $out
      for d in $drop; do
        rm -r "$out/$d"
      done
    ''
    + lib.optionalString dropScripts ''
      for f in $out/bin/*; do
        if [ ! -L "$f" ] && [ "$(head -c 2 "$f")" = "#!" ]; then rm "$f"; fi
      done
      find $out/bin -xtype l -delete
    ''
    # Scripts and static programs are not dynamically linked ELF files and have no run path. For all
    # others, check that each needed library is on the run path or in the directory of the
    # interpreter, which is glibc's. Otherwise the copy would not run.
    + ''
      find $out -type f | while read -r f; do
        rpath=$(patchelf --print-rpath "$f" 2>/dev/null) || continue
        old=${from}/lib
        new=''${rpath//"$old"/$out/lib}
        ${lib.concatMapStrings (r: ''
          old=${r.from}/lib
          new=''${new//"$old"/${r.to}/lib}
        '') relink}
        [ "$new" = "$rpath" ] || patchelf --set-rpath "$new" "$f"
        interp=$(patchelf --print-interpreter "$f" 2>/dev/null) || interp=
        # The loader replaces $ORIGIN, in either spelling, by the file's directory.
        dirs=''${new//'$ORIGIN'/''${f%/*}}
        dirs=''${dirs//"\''${ORIGIN}"/''${f%/*}}
        for n in $(patchelf --print-needed "$f"); do
          (
            IFS=:
            for d in $dirs ''${interp%/*}; do [ -e "$d/$n" ] && exit 0; done
            exit 1
          ) || {
            echo "error: $f needs $n, which is not on its run path $new" >&2
            exit 1
          }
        done
      done
    ''
    + fix
  )

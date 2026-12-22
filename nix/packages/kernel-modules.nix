# Builds an image's kernel module tree from nixpkgs's prebuilt one. It also checks that a tree has
# the modules an image loads and those its modules depend on.
#
#   chalkos-kernel-modules filter SOURCE OUT DIRECTORIES NAMES [EXTRA...]
#     copies these modules with their dependencies and soft dependencies to OUT, then runs depmod:
#     - from SOURCE, those in the directories listed in the file DIRECTORIES. The directories are
#       relative to the tree's kernel/ directory; . is all of them.
#     - from SOURCE, those listed in the file NAMES.
#     - the out-of-tree modules of the EXTRA packages.
#     OUT has the files themselves and no links, so it is a complete module tree.
#     It fails for a directory without modules, a name modprobe does not know, two EXTRA packages
#     with the same module file, and a dependency of an out-of-tree module that is neither in SOURCE
#     nor in EXTRA.
#   chalkos-kernel-modules check TREE NAMES
#     fails unless every module listed in the file NAMES is in TREE or built into the kernel, and
#     the dependencies of every module in TREE are there too.
{
  lib,
  writeShellApplication,
  coreutils,
  findutils,
  gawk,
  gnused,
  kmod,
}:
writeShellApplication {
  name = "chalkos-kernel-modules";
  meta.license = lib.licenses.asl20;
  runtimeInputs = [
    coreutils
    findutils
    gawk
    gnused
    kmod
  ];
  text = ''
    # Prints the only kernel version below TREE/lib/modules.
    version() {
      local versions
      versions=$(ls "$1/lib/modules")
      if [[ $(wc -w <<<"$versions") != 1 ]]; then
        echo "error: $1 holds modules of kernels '$versions', want one" >&2
        exit 1
      fi
      echo "$versions"
    }

    # Prints the module files needed to load a module, with its own file last. The paths are
    # relative to the tree's version directory. A built-in module prints nothing. modprobe resolves
    # aliases and dashes.
    resolve() {
      local tree=$1 version=$2 name=$3 out
      out=$(modprobe --config no-config -d "$tree" -S "$version" --ignore-install --show-depends "$name" 2>/dev/null) || return 1
      awk -v root="$tree/lib/modules/$version/" '$1 == "insmod" && index($2, root) == 1 { print substr($2, length(root) + 1) }' <<<"$out"
    }

    # Lists the module files below a directory, compressed or not. An out-of-tree module package
    # also has the certificate that its modules are signed with, <module>.ko.cer, which must not
    # match.
    moduleFiles() {
      find -L "$1" -regextype posix-extended -regex '.*\.ko(\.(xz|zst|gz))?'
    }

    # Turns module files, read from stdin, into the kernel's names of the modules.
    moduleNames() {
      sed -E 's|.*/||; s|\.ko(\.[a-z]+)?$||; s|-|_|g' | sort -u
    }

    # For each module file read from stdin, prints "depends MODULE DEPENDENCY" for each dependency
    # in its modinfo, and "softdep MODULE DEPENDENCY" for each soft dependency.
    dependencies() {
      xargs -r modinfo | awk '
        $1 == "filename:" { module = $2; sub(".*/", "", module); sub("[.]ko([.][a-z]+)?$", "", module); gsub("-", "_", module) }
        $1 == "depends:" && NF > 1 { n = split($2, deps, ","); for (i = 1; i <= n; i++) { d = deps[i]; gsub("-", "_", d); print "depends", module, d } }
        $1 == "softdep:" { for (i = 2; i <= NF; i++) if ($i != "pre:" && $i != "post:") print "softdep", module, $i }'
    }

    # Writes modules.order and modules.cer for the modules listed in the file SELECTED to the
    # directory OUT, from those of the tree at ROOT. nixpkgs's modules.cer has the DER certificate
    # of each module, in the order of the lines in modules.order. NixOS adds those of the
    # out-of-tree modules when it joins the trees.
    certificates() {
      local root=$1 selected=$2 out=$3 work offset length
      work=$(mktemp -d)
      # Finds the offset and length of each certificate, a DER SEQUENCE. A length below 128 takes
      # one byte. Otherwise the low bits of the first byte are the number of length bytes.
      od -An -v -tu1 "$root/modules.cer" | awk '
        { for (i = 1; i <= NF; i++) b[n++] = $i }
        END {
          for (p = 0; p < n; p += h + l) {
            if (b[p] != 48) { print "error: modules.cer holds no certificate at byte " p > "/dev/stderr"; exit 1 }
            h = 2; l = b[p + 1]
            if (l >= 128) { k = l - 128; l = 0; for (j = 0; j < k; j++) l = l * 256 + b[p + 2 + j]; h += k }
            print p, h + l
          }
        }' >"$work/certificates"
      if [[ $(wc -l <"$work/certificates") != $(wc -l <"$root/modules.order") ]]; then
        echo "error: $root/modules.cer holds $(wc -l <"$work/certificates") certificates for the $(wc -l <"$root/modules.order") modules of modules.order" >&2
        exit 1
      fi
      sed -E 's/\.ko\.[a-z]+$/.ko/' "$selected" >"$work/selected"
      paste -d ' ' "$root/modules.order" "$work/certificates" |
        awk 'NR == FNR { want[$0] = 1; next } $1 in want' "$work/selected" - >"$work/kept"
      cut -d ' ' -f 1 "$work/kept" >"$out/modules.order"
      while read -r _ offset length; do
        dd if="$root/modules.cer" iflag=skip_bytes,count_bytes skip="$offset" count="$length" status=none
      done <"$work/kept" >"$out/modules.cer"
      rm -r "$work"
    }

    filter() {
      local source=$1 out=$2 directories=$3 names=$4 extras=("''${@:5}")
      local version root work failed=0 dir prefix name before after kind module dependency extra
      version=$(version "$source")
      root=$source/lib/modules/$version
      work=$(mktemp -d)
      : >"$work/selected"

      while read -r dir; do
        [[ -n $dir ]] || continue
        prefix=kernel/$dir/
        if [[ $dir == . ]]; then prefix=kernel/; fi
        if ! awk -F: -v prefix="$prefix" 'index($1, prefix) == 1 { print $1; found = 1 } END { exit !found }' \
          "$root/modules.dep" >>"$work/selected"; then
          echo "error: no kernel module below $dir" >&2
          failed=1
        fi
      done <"$directories"
      while read -r name; do
        [[ -n $name ]] || continue
        if ! resolve "$source" "$version" "$name" >>"$work/selected"; then
          echo "error: unknown kernel module $name, named by chalkos.kernel.extraModules or a module group" >&2
          failed=1
        fi
      done <"$names"

      # Add what the out-of-tree modules depend on from the kernel's tree, except for modules that
      # they bring themselves.
      for extra in "''${extras[@]}"; do
        if [[ -d $extra/lib/modules/$version ]]; then moduleFiles "$extra/lib/modules/$version"; fi
      done >"$work/extra"
      moduleNames <"$work/extra" >"$work/extraNames"
      dependencies <"$work/extra" >"$work/extraDependencies"
      while read -r kind module dependency; do
        if grep -qxF "$dependency" "$work/extraNames"; then continue; fi
        if ! resolve "$source" "$version" "$dependency" >>"$work/selected" && [[ $kind == depends ]]; then
          echo "error: the out-of-tree module $module depends on $dependency, which the kernel does not have" >&2
          failed=1
        fi
      done <"$work/extraDependencies"
      if [[ $failed != 0 ]]; then exit 1; fi

      # Add the dependencies of the selected modules, which modules.dep lists in full, and their
      # soft dependencies, until the selection stops growing.
      sort -u "$work/selected" -o "$work/selected"
      while :; do
        before=$(wc -l <"$work/selected")
        awk -F': *' 'NR == FNR { want[$0] = 1; next } ($1 in want) && $2 != "" { n = split($2, deps, " "); for (i = 1; i <= n; i++) print deps[i] }' \
          "$work/selected" "$root/modules.dep" >"$work/added"
        moduleNames <"$work/selected" >"$work/loaded"
        awk 'NR == FNR { want[$0] = 1; next } $1 == "softdep" { m = $2; gsub("-", "_", m); if (m in want) for (i = 3; i <= NF; i++) if ($i != "pre:" && $i != "post:") print $i }' \
          "$work/loaded" "$root/modules.softdep" | sort -u | while read -r name; do
          # Skip a soft dependency that the tree does not have, like modprobe does.
          resolve "$source" "$version" "$name" || true
        done >>"$work/added"
        sort -u "$work/selected" "$work/added" -o "$work/selected"
        after=$(wc -l <"$work/selected")
        if [[ $before == "$after" ]]; then break; fi
      done

      mkdir -p "$out/lib/modules/$version"
      (cd "$root" && xargs -r -a "$work/selected" cp --parents --no-preserve=mode -t "$out/lib/modules/$version")
      cp --no-preserve=mode "$root"/modules.builtin "$root"/modules.builtin.modinfo "$out/lib/modules/$version/"
      certificates "$root" "$work/selected" "$out/lib/modules/$version"

      # Copy the out-of-tree modules into the tree, following links. Collect the certificates they
      # are signed with, which are appended to modules.cer after depmod.
      mkdir "$work/certificates"
      for extra in "''${extras[@]}"; do
        [[ -d $extra/lib/modules/$version ]] || continue
        while read -r module; do
          if [[ -e $out/lib/modules/$version/$module ]]; then
            echo "error: two packages of boot.extraModulePackages hold $module" >&2
            exit 1
          fi
          (cd "$extra/lib/modules/$version" && cp --parents --no-preserve=mode "$module" "$out/lib/modules/$version")
          if [[ -f $extra/lib/modules/$version/''${module%.ko*}.ko.cer ]]; then
            (cd "$extra/lib/modules/$version" && cp --parents --no-preserve=mode "''${module%.ko*}.ko.cer" "$work/certificates")
          fi
        done < <(cd "$extra/lib/modules/$version" && moduleFiles . | sed 's|^\./||')
      done

      depmod -b "$out" -C no-config "$version"
      # Append the certificates of the out-of-tree modules to modules.cer in the order of
      # modules.dep, like NixOS does when it joins the trees. Modules without a certificate are
      # skipped.
      awk -F: '{ print $1 }' "$out/lib/modules/$version/modules.dep" | while read -r module; do
        if [[ -f $work/certificates/''${module%.ko*}.ko.cer ]]; then cat "$work/certificates/''${module%.ko*}.ko.cer"; fi
      done >>"$out/lib/modules/$version/modules.cer"
      echo "kept $(wc -l <"$work/selected") of $(wc -l <"$root/modules.dep") kernel modules and $(wc -l <"$work/extra") out-of-tree ones"
      rm -r "$work"
    }

    check() {
      local tree=$1 names=$2 version root work name missing=() failed=0 module dependency
      version=$(version "$tree")
      root=$tree/lib/modules/$version
      while read -r name; do
        [[ -n $name ]] || continue
        resolve "$tree" "$version" "$name" >/dev/null || missing+=("$name")
      done <"$names"
      if [[ ''${#missing[@]} != 0 ]]; then
        echo "error: the image loads kernel modules its module tree does not hold: ''${missing[*]}" >&2
        echo "add them with chalkos.kernel.extraModules, or their group to chalkos.kernel.moduleGroups" >&2
        failed=1
      fi

      # depmod omits a dependency it cannot find from modules.dep, so read the dependencies with
      # modinfo.
      work=$(mktemp -d)
      moduleFiles "$root" >"$work/modules"
      {
        moduleNames <"$work/modules"
        if [[ -f $root/modules.builtin ]]; then moduleNames <"$root/modules.builtin"; fi
      } >"$work/names"
      dependencies <"$work/modules" | awk 'NR == FNR { have[$0] = 1; next } $1 == "depends" && !($3 in have) { print $2, $3 }' \
        "$work/names" - >"$work/missing"
      while read -r module dependency; do
        echo "error: the kernel module $module depends on $dependency, which the image's module tree does not hold" >&2
        failed=1
      done <"$work/missing"
      if [[ -s $work/missing ]]; then
        echo "add the missing modules to chalkos.kernel.extraModules, or their group to chalkos.kernel.moduleGroups" >&2
      fi
      rm -r "$work"
      if [[ $failed != 0 ]]; then exit 1; fi
    }

    case ''${1:-} in
      filter) filter "''${@:2}" ;;
      check) check "''${@:2}" ;;
      *)
        echo "usage: chalkos-kernel-modules filter SOURCE OUT DIRECTORIES NAMES [EXTRA...] | check TREE NAMES" >&2
        exit 2
        ;;
    esac
  '';
}

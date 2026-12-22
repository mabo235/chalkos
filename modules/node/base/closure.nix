# What the store leaves out. The node boots the kernel and the initrd from the UKI on the ESP, so
# the system does not link them. Nobody logs in to nodes, so the system path has only what chalkos's
# and the image's modules add, without NixOS's default packages. Each unit declares its tools in its
# own path.
{
  config,
  lib,
  options,
  pkgs,
  ...
}:
let
  # Regexes for the store paths of shells that a node must not have, such as bash-5.3p15,
  # bash-interactive-5.3p15 and busybox-static-x86_64-unknown-linux-musl-1.37.0. bash-completion
  # must not match. nixpkgs inserts each regex unquoted into a bash test, so do not use parentheses
  # or a bar.
  shells =
    lib.concatMap
      (name: [
        "^${builtins.storeDir}/[0-9a-z]+-${name}-[0-9]"
        "^${builtins.storeDir}/[0-9a-z]+-${name}-static-"
      ])
      [
        "bash"
        "bash-interactive"
        "dash"
        "busybox"
        "toybox"
        "mksh"
        "oksh"
        "loksh"
        "ksh"
        "yash"
        "zsh"
        "fish"
        "tcsh"
        "nushell"
      ];
  # The file names of shell programs, which a package with another name may contain.
  shellPrograms = [
    "sh"
    "ash"
    "bash"
    "dash"
    "ksh"
    "mksh"
    "oksh"
    "yash"
    "zsh"
    "fish"
    "csh"
    "tcsh"
    "nu"
    "busybox"
    "toybox"
  ];
  shellsChecked = !config.chalkos.debug.tools && !config.chalkos.shell.allow;
  # Defines the bash function chalkosNoShell <what> <closureInfo>. It fails the build if the closure
  # has a shell or a program with the name of one. The system's build runs it on the system, its
  # extra dependencies and its initrd. A build that packs the system in another way, such as the
  # container platform's OCI image, runs it on what it packs.
  noShell = pkgs.writeText "chalkos-no-shell.sh" ''
    chalkosNoShell() {
      local found programs shell
      [ -n "$2" ] || return 0
      if found=$(grep -E ${lib.escapeShellArg (lib.concatStringsSep "|" shells)} "$2/store-paths"); then
        echo "error: $1 holds a shell, which a node never runs:" >&2
        for shell in $found; do
          echo "  $shell, referenced by" >&2
          awk -v shell="$shell" '
            s == 0 { path = $0; s = 1; next }
            s < 4 { s++; next }
            s == 4 { n = $0; s = n > 0 ? 5 : 0; next }
            $0 == shell && path ~ /-chalkos-initrd-sources$/ { print "    boot.initrd.systemd.storePaths, contents or initrdBin" }
            $0 == shell && path != shell && path !~ /-chalkos-initrd-sources$/ { print "    " path }
            { if (--n == 0) s = 0 }
          ' "$2/registration" >&2
        done
        echo "Do without the shell, as chalkos's guide Keep an image shell-free shows, or set chalkos.shell.allow = true to keep it." >&2
        exit 1
      fi
      tr '\n' '\0' <"$2/store-paths" >store-paths
      programs=$(find -files0-from store-paths \( ${
        lib.concatMapStringsSep " -o " (p: "-name ${p}") shellPrograms
      } \) \( -type l -o -type f -perm -0100 \))
      rm store-paths
      if [ -n "$programs" ]; then
        echo "error: $1 holds programs named after a shell, which a node never runs:" >&2
        printf '  %s\n' $programs >&2
        echo "Do without them, as chalkos's guide Keep an image shell-free shows, or set chalkos.shell.allow = true to keep them." >&2
        exit 1
      fi
    }
  '';
  # What the initrd's store paths reference. make-initrd-ng copies part of it into the initrd, whose
  # archive records no references.
  initrdSources = pkgs.writeText "chalkos-initrd-sources" (
    lib.concatMapStringsSep "\n" (p: "${p.source}") (
      lib.filter (p: p.enable) config.boot.initrd.systemd.storePaths
    )
  );
in
{
  options.chalkos.debug.tools = lib.mkOption {
    type = lib.types.bool;
    default = false;
    description = ''
      Add bash, coreutils, grep, sed, findutils, procps, iproute2 and util-linux to the system
      path; systemd, less, nftables and kmod are on it already. Without the debug tools the
      system path holds no shell, and the build fails when a shell gets into the image unless
      [`chalkos.shell.allow`](#chalkosshellallow) is set. With them the image carries bash and
      allows a shell, and still has no `/bin/sh`. Nodes have no logins; a flavor that runs
      workloads may reach the tools from a privileged workload on the node.
    '';
  };

  options.chalkos.shell.allow = lib.mkOption {
    type = lib.types.bool;
    default = false;
    description = ''
      Let a shell, such as bash, dash or busybox, into the image's system or its initrd. Without
      it the build fails when one gets in, and names the shell's store paths and what references
      them. Nodes run no shell: nothing on them needs one, and a shell an attacker finds is the
      first tool they use.

      Set it on an image whose own units, outputs' checks, validators or diagnostics are shell
      scripts, such as those `pkgs.writeShellScript` and `pkgs.writeShellApplication` write,
      and to keep a package whose scripts the image does not run. A script still names its
      shell by its store path: the image has no `/bin/sh` either way.
      [Keep an image shell-free](../build/shell-free.md) shows how to find what brings a shell
      in and how to do without it. The debug tools allow a shell too.
    '';
  };

  config = {
    environment.corePackages = lib.mkForce [ ];
    environment.defaultPackages = lib.mkForce [ ];
    environment.systemPackages = lib.mkIf config.chalkos.debug.tools [
      pkgs.coreutils
      pkgs.gnugrep
      pkgs.gnused
      pkgs.findutils
      pkgs.procps
      pkgs.iproute2
      pkgs.util-linux
      pkgs.bashInteractive
    ];
    programs.nano.enable = false;
    security.sudo.enable = false;
    fonts.fontconfig.enable = false;
    boot.bcache.enable = false;
    boot.kexec.enable = false;
    i18n.defaultLocale = "C.UTF-8";
    i18n.supportedLocales = [ "C.UTF-8/UTF-8" ];

    # xfs_scrub needs python, ICU and GLib. Nodes only run mkfs.xfs, xfs_growfs and xfs_repair.
    nixpkgs.overlays = [
      (_: prev: {
        xfsprogs = prev.xfsprogs.overrideAttrs (old: {
          configureFlags = old.configureFlags ++ [
            "--enable-scrub=no"
            "--enable-libicu=no"
          ];
          buildInputs = lib.filter (
            p:
            !lib.elem (lib.getName p) [
              "icu4c"
              "python3"
            ]
          ) old.buildInputs;
          # Remove xfsprogs's shell scripts, such as xfs_admin, xfs_info and fsck.xfs, because nodes
          # have no shell to run them. This has to follow the fixup, which moves the tools to $bin.
          postFixup = (old.postFixup or "") + ''
            for f in $bin/bin/*; do
              if [ "$(head -c 2 "$f")" = "#!" ]; then rm "$f"; fi
            done
          '';
        });
        # Remove mtools's shell scripts. Nodes do not use mtools, but NixOS adds it together with
        # dosfstools. pkgs.chalkos.trimPackage does not work here, because the mtools program
        # contains its own store path, so rebuild the package.
        mtools = prev.mtools.overrideAttrs (old: {
          postInstall = (old.postInstall or "") + ''
            for f in $out/bin/*; do
              if [ "$(head -c 2 "$f")" = "#!" ]; then rm "$f"; fi
            done
          '';
        });
        # The firewall's command-line tool is a bash script for interactive use.
        nixos-firewall-tool = prev.runCommand "nixos-firewall-tool-empty" { } "mkdir $out";
      })
    ];

    # xfsprogs without xfs_scrub has no xfs_scrub_all unit. NixOS still sets that unit's PATH, which
    # would create a unit with nothing else in it.
    systemd.suppressedSystemUnits = [ "xfs_scrub_all.service" ];

    system.build.chalkosInitrdSources = initrdSources;
    system.build.chalkosNoShell = noShell;
    system.build.chalkosShellsChecked = shellsChecked;
    system.systemBuilderCommands = lib.mkMerge [
      # Fail the build if the system, its extra dependencies or the initrd contain a shell. This
      # runs before nixpkgs's check of the same regexes, because it also reports what references
      # each shell.
      #
      # $closureInfo is the system's closure without the extra dependencies. nixpkgs makes it for
      # the forbidden regexes from a copy of the system. In that copy's own build it is empty, and
      # the copy has no extra dependencies.
      (lib.mkIf shellsChecked (
        lib.mkBefore ''
          source ${noShell}
          chalkosNoShell "the image's system" "$closureInfo"
          if [ -n "$closureInfo" ]; then
            chalkosNoShell "the image's extra dependencies" ${
              pkgs.closureInfo { rootPaths = config.system.extraDependencies; }
            }
          fi
          ${lib.optionalString (!config.boot.isContainer) ''
            chalkosNoShell "the image's initrd" ${pkgs.closureInfo { rootPaths = [ initrdSources ]; }}
          ''}
        ''
      ))
      # NixOS links both into the system's store path, except in a container.
      (lib.mkIf (!config.boot.isContainer) (
        lib.mkAfter ''
          rm $out/kernel $out/initrd
        ''
      ))
    ];
    # nixos-init reads the system's bootspec in the initrd, so keep it, but without the initrd. A
    # bootspec must have a kernel, so set it to the UKI's path on the ESP. Nothing boots from that
    # path: only nixos-init's find-etc reads boot.json, to find /etc. The path becomes wrong when an
    # upgrade gives the UKI another generation or boot counting renames it.
    boot.bootspec.writer = lib.mkForce ''
      ${options.boot.bootspec.writer.default}
      ${lib.getExe pkgs.buildPackages.jq} --sort-keys --arg kernel /efi${config.image.repart.verityStore.ukiPath} \
        '."org.nixos.bootspec.v1" |= (del(.initrd) | .kernel = $kernel)' $out/boot.json >boot.json
      mv boot.json $out/boot.json
    '';
    # Fail the build if something else adds the kernel, the initrd or a shell again. The debug tools
    # and chalkos.shell.allow permit a shell. The string context is dropped, so that the system's
    # build does not depend on the paths.
    system.forbiddenDependenciesRegexes =
      lib.optionals (!config.boot.isContainer) (
        map (path: "^${lib.escapeRegex (builtins.unsafeDiscardStringContext "${path}")}$") [
          config.boot.kernelPackages.kernel
          config.system.build.initialRamdisk
        ]
      )
      ++ lib.optionals shellsChecked shells;
  };
}

# Checks of the images' hardening:
#
# - no-shell: the images have no shell.
# - no-shell-calls: no program may run a shell, unless the allow-list says why it never does.
# - noexec-mounts: no writable mount allows programs, and no unit runs programs from outside the
#   store, unless mayExec says why.
# - unit-sandbox: no unit has the full capability bounding set, unless mayRunAsFullRoot says why.
#
# If one of the last three refuses a new unit or package, add it to the allow-list with the reason.
# no-shell has no allow-list: the image must leave the shell out.
{
  pkgs,
  self,
  checkLib,
  testing,
  fixtures,
  ...
}:
let
  inherit (pkgs) lib;
  # The image without a flavor, built like a release image: without the debug tools and without
  # chalkos.shell.allow.
  plain = fixtures.plain-metal.nixos;
  # The images for the unit checks: the plain image, the KVM test image, because its platform adds
  # units, and the installer.
  unitImages = {
    inherit plain;
    kvm = checkLib.worker;
    installer = testing.installer.nixos;
  };
  # The enabled units in each of unitImages that chalkos's own modules define or change: the node
  # modules, the platforms and the installer. The test images' modules are left out.
  ownUnits = lib.mapAttrs (
    _: image:
    lib.filter (name: image.config.systemd.services.${name}.enable or false) (
      lib.unique (
        lib.concatMap (
          d:
          lib.optionals (
            lib.hasPrefix "${self}/modules/" d.file && !lib.hasPrefix "${self}/modules/testing/" d.file
          ) (lib.attrNames d.value)
        ) image.options.systemd.services.definitionsWithLocations
      )
    )
  ) unitImages;
  # The services of the image unitImages.${name}.
  servicesOf = name: unitImages.${name}.config.systemd.services;
in
{
  # The plain image and the release images have no /bin/sh and no shell on the system path.
  # nixos-init, which sets up the system in the initrd, gets no sh or env binary to link, and the
  # system has no bash activation script.
  #
  # These images are built without the debug tools and chalkos.shell.allow. Their builds therefore
  # already fail if a shell is in the system or in what the initrd's store paths reference. The
  # plain image's build must also fail for a link below /usr to a shell script, whose shell only the
  # links reference, and for one to a program called sh.
  #
  # The plain image's firewall stays on. NixOS's bashless profile would turn it off, but chalkos
  # does not import it.
  no-shell =
    let
      release = self.releaseImages.${pkgs.stdenv.hostPlatform.system};
      images = {
        plain = plain.config;
      }
      // lib.mapAttrs (
        name: image:
        let
          c = image.nixos.config;
        in
        assert lib.assertMsg (
          !c.chalkos.debug.tools && !c.chalkos.shell.allow
        ) "no-shell: the release image ${name} allows a shell";
        c
      ) release;
      # Plain images with a link below /usr. Their builds must fail.
      refused =
        lib.mapAttrs
          (
            _: tool:
            pkgs.testers.testBuildFailure
              (plain.extendModules {
                modules = [ { chalkos.usr.links."bin/foo" = tool; } ];
              }).config.system.build.toplevel
          )
          {
            shellScript = "${pkgs.writeShellScript "foo" "true"}";
            programNamedSh = "${
              pkgs.writeTextFile {
                name = "chalkos-not-a-shell";
                text = "";
                executable = true;
                destination = "/bin/sh";
              }
            }/bin/sh";
          };
      # The plain image as a container. Its build runs the shell check on its OCI image.
      plainContainer = fixtures.plain-container;
      inputs = {
        nativeBuildInputs = [ pkgs.jq ];
        container = plainContainer;
      }
      // refused;
      # The script with which NixOS loads and reloads the plain image's firewall.
      firewall =
        lib.findFirst (lib.hasSuffix "-nftables-rules")
          (throw "the plain image's nftables.service runs no nftables-rules script")
          plain.config.systemd.services.nftables.serviceConfig.ExecStart;
    in
    pkgs.runCommand "chalkos-no-shell" inputs ''
      fail() { echo "error: $*" >&2; exit 1; }
      grep -q "the image's extra dependencies holds a shell" $shellScript/testBuildFailure.log \
        || fail "the plain image builds with a link below /usr to a shell script"
      grep -q "holds programs named after a shell" $programNamedSh/testBuildFailure.log \
        || fail "the plain image builds with a link below /usr to a program named sh"
      ${lib.concatStrings (
        lib.mapAttrsToList (name: c: ''
          top=${c.system.build.toplevel}
          jq -e '."org.nixos.nixos-init.v1" | (has("sh_binary") or has("env_binary")) | not' $top/boot.json >/dev/null \
            || fail "the ${name}'s bootspec gives nixos-init a /bin/sh or /usr/bin/env to link"
          [ ! -e $top/activate ] || fail "the ${name} has an activation script"
          for sh in sh bash; do
            [ ! -e $top/sw/bin/$sh ] || fail "the ${name}'s system path holds $sh"
          done
          for p in ${toString c.system.fsPackages}; do
            [ ! -e $p/bin/fsck.btrfs ] || fail "the ${name}'s btrfs-progs holds fsck.btrfs, a bash script"
          done
        '') images
      )}
      grep -q '^ *table inet nixos-fw {' ${firewall} || fail "the plain image's firewall has no nixos-fw table"
      [ ! -e ${plainContainer.nixos.config.system.build.toplevel}/init ] \
        || fail "the plain container image's system has NixOS's bash init"
      touch $out
    '';

  # Finds the ELF files in the plain and release images that may run a shell. These import system,
  # popen or wordexp, for which glibc runs /bin/sh, or contain the string /bin/sh, as with Go and
  # execl. The scan covers each image's system and what its initrd's store paths reference.
  #
  # Each such file must be on the allow-list with the reason why it never runs a shell on a node. An
  # entry is the package's name without the version and the path below the package, such as
  # less/bin/less, or a glob. For a new file, avoid the shell, drop the file from the image, or add
  # it to the list with a reason.
  #
  # libkbdfile only pipes a compressed keymap or font through a tool if it cannot open the tool's
  # library. Each image's console keymap must therefore load with the tools disabled, the way
  # systemd-vconsole-setup runs loadkeys. Each initrd must have the zlib that libkbdfile opens for a
  # gzipped keymap or font.
  no-shell-calls =
    let
      release = self.releaseImages.${pkgs.stdenv.hostPlatform.system};
      checked = {
        plain = {
          nixos = plain;
        };
      }
      // release;
      keymaps = lib.concatStrings (
        lib.mapAttrsToList (
          name: image:
          let
            c = image.nixos.config;
          in
          lib.optionalString c.console.enable ''
            KBDFILE_IGNORE_DECOMP_UTILS=1 LOADKEYS_KEYMAP_PATH='${c.environment.etc.kbd.source}/keymaps/**' \
              ${c.systemd.package.kbd}/bin/loadkeys -b -u ${lib.escapeShellArg c.console.keyMap} >/dev/null \
              || fail "the ${name}'s keymap ${c.console.keyMap} does not load with the decompression tools disabled"
            initrdZlib ${name} ${c.boot.initrd.systemd.package.kbd} ${c.system.build.initialRamdisk}/initrd
          ''
        ) checked
      );
      closure = pkgs.closureInfo {
        rootPaths = lib.concatMap (
          image: with image.nixos.config.system.build; [
            toplevel
            chalkosInitrdSources
          ]
        ) (lib.attrValues checked);
      };
      allowed = {
        "glibc/lib/libc.so.6" = "implements system, popen and wordexp";
        "systemd/*" =
          "the shell of user records without one, debug-shell.service, emergency mode, run0, systemd-run --shell and systemd-nspawn, none of which a node runs";
        "systemd-minimal/*" = allowed."systemd/*";
        "util-linux/*" =
          "the shell that login, su, runuser, script, nsenter, unshare and flock start when not given a command, which a node never leaves out";
        "util-linux-minimal/*" = allowed."util-linux/*";
        "shadow/*" = "login shells and vipw's editor; nodes have no logins";
        "linux-pam/lib/security/pam_shells.so" =
          "checks a login shell against /etc/shells; nodes have no logins";
        "coreutils/bin/coreutils" = "chroot without a command runs a shell; nothing runs chroot";
        "kmod/*" = "runs the install and remove commands of modprobe.d, which no image sets";
        "e2fsprogs/*" =
          "mke2fs -c and e2fsck -c run badblocks, debugfs runs a pager and libss runs a command after !; chalkos runs mke2fs and e2fsck without -c";
        "chrony/bin/chronyd" =
          "mails a clock change through the mailonchange directive, which chrony.conf never sets";
        "gnused/bin/sed" = "the e command and the e flag of s, which no unit's sed script uses";
        "kbd/bin/spawn_console" = "nothing runs it";
        "kbd/bin/spawn_login" = allowed."kbd/bin/spawn_console";
        "kbd/bin/resizecons" = allowed."kbd/bin/spawn_console";
        "kbd/lib/libkbdfile.so*" =
          "pipes a compressed keymap or font through a tool only when it cannot open the tool's library from its runpath, which below holds for the images' keymaps and initrds";
        "less/bin/less" = "shell escapes, LESSOPEN and the editor of an interactive session";
        "procps/bin/top" = "interactive";
        "procps/bin/watch" = "runs its command through a shell; interactive";
        "ncurses/bin/tput" = "tput init and reset run the terminal's init program; interactive";
        "ncurses/bin/tset" = allowed."ncurses/bin/tput";
        "npth/lib/libnpth.so*" = "wraps system for gnupg's threads";
        "gnupg/bin/gpg" = "shows photo IDs with a viewer; systemd-importd's verification shows none";
        "numactl/bin/numastat" = "reads other tools' output; qemu-ga links libnuma and runs no numastat";
        "rdma-core/bin/ibacm" = "a daemon no image runs";
        "glib/lib/libglib-2.0.so*" =
          "runs a script without #! through a shell; qemu-ga, which links GLib, runs commands only for guest-exec, which it does not allow";
        "libarchive/lib/libarchive.so*" = "writes #!/bin/sh into shar archives, which nothing writes";
        "audit/lib/libauparse.so*" = "names /usr/bin/sh among the shells it interprets in audit records";
        "tpm2-tss/lib/libtss2-tcti-cmd.so*" = "the cmd TCTI runs a command; chalkos uses the device TCTI";
        "iproute2/bin/tc" = "tc exec bpf runs a shell; nothing on a node runs it";
        "mtools/bin/mtools" =
          "expands a drive's file name from mtools.conf through a shell; nodes run no mtools";
        "erofs-utils/bin/mount.erofs" =
          "runs a shell for a FUSE mount alone; nodes mount erofs in the kernel";
        "nixos-init/bin/nixos-init" =
          "links /bin/sh when the bootspec names a shell, which the no-shell check holds it does not";
        "nixos-system-nixos/init" = allowed."nixos-init/bin/nixos-init";
      };
    in
    pkgs.runCommand "chalkos-no-shell-calls" { nativeBuildInputs = [ pkgs.pax-utils ]; } ''
      fail() { echo "error: $*" >&2; exit 1; }
      # Whether the initrd has libz.so.1 in a directory of the runpath of its libkbdfile.
      initrdZlib() {
        ${lib.getExe' pkgs.libarchive "bsdtar"} -tf "$3" | sed 's|^\./||; s|^|/|' >initrd-files
        rpath=$(scanelf -q -F '%r' "$2/lib/libkbdfile.so.1" | cut -d' ' -f1)
        for dir in ''${rpath//:/ }; do
          if grep -qx "$dir/libz.so.1" initrd-files; then return; fi
        done
        fail "the $1's initrd lacks the zlib that libkbdfile opens"
      }
      ${keymaps}
      xargs scanelf -R -y -q -B -s -system,-popen,-wordexp -F '%s %F' <${closure}/store-paths \
        | sed 's/@[^ ,]*//g' >calls
      # Match /bin/sh as a whole word, but not /bin/shutdown.
      xargs grep -rlaE '/bin/sh([^A-Za-z0-9_.-]|$)' <${closure}/store-paths >strings || true
      xargs -r scanelf -q -B -F '%F' <strings | sed 's|^|/bin/sh |' >>calls
      sort -u calls | while read -r what file; do
        rest=''${file#"$NIX_STORE"/*-}
        package=''${rest%%/*}
        id=''${package%%-[0-9]*}/''${rest#*/}
        case $id in
          ${lib.concatStringsSep "|" (lib.attrNames allowed)}) ;;
          *) echo "error: $id ($file) may run a shell: it calls $what" >&2; touch failed ;;
        esac
      done
      if [ -e failed ]; then
        echo "Run it without a shell, leave it out of the image, or allow it in nix/checks/hardening.nix with the reason it never runs one on a node." >&2
        exit 1
      fi
      touch $out
    '';

  # In fstab, the plain image's writable file systems are all noexec, nosuid and nodev: the root
  # tmpfs, /run, /dev/shm, the outputs' tmpfs and the ESP. /dev, which has the devices, is noexec.
  # The plain image has no exec paths. Those that an image's modules add must reach
  # chalkos-storage's generator, which mounts them.
  #
  # Every unit that chalkos's modules define or change must only run programs from the store,
  # through chalkosLib.sandbox.noExec, or be in mayExec with a reason.
  noexec-mounts =
    let
      images = {
        plain = plain.config;
        kvm = checkLib.worker.config;
      };
      # The plain image with some exec paths.
      withExecPaths =
        (plain.extendModules {
          modules = [
            {
              chalkos.storage.execPaths = {
                "/var/lib/acme" = {
                  suid = true;
                };
                "/var/lib/acme-dev" = {
                  dev = true;
                };
              };
            }
          ];
        }).config;
      # The units of chalkos's modules that may run programs from outside the store, grouped by
      # reason. A unit whose mounts the host must see cannot have its own mount namespace, and
      # systemd's units keep the sandboxes systemd gives them.
      mayExec = {
        chalkd = "mounts volumes and the ESP, which the host must see";
        systemd-bless-boot = "systemd's; chalkos names its ESP alone";
      };
      noExec =
        s:
        s.serviceConfig.NoExecPaths or null == [ "/" ]
        && s.serviceConfig.ExecPaths or null == [ "/nix/store" ];
      units = ownUnits;
      unitFailures =
        name: own:
        map (
          unit:
          "the ${name}'s ${unit} may run programs from outside the store: give it chalkosLib.sandbox.noExec, or list it in mayExec in nix/checks/hardening.nix with the reason"
        ) (lib.filter (unit: !(mayExec ? ${unit}) && !noExec (servicesOf name).${unit}) own);
      allOwn = lib.unique (lib.concatLists (lib.attrValues units));
      stale = lib.filter (
        unit:
        !lib.elem unit allOwn
        || lib.any (name: lib.elem unit units.${name} && noExec (servicesOf name).${unit}) (
          lib.attrNames units
        )
      ) (lib.attrNames mayExec);
      fstabLine =
        name: c: mountPoint: flags:
        let
          fs = c.fileSystems.${mountPoint} or null;
          missing = lib.subtractLists (if fs == null then [ ] else fs.options) flags;
        in
        lib.optional (fs == null || missing != [ ])
          "the ${name}'s ${mountPoint} lacks ${
            lib.concatStringsSep "," (if fs == null then flags else missing)
          }";
      writable = [
        "nosuid"
        "nodev"
        "noexec"
      ];
      mountFailures =
        name: c:
        lib.concatMap (p: fstabLine name c p writable) (
          [
            "/"
            "/run"
            "/dev/shm"
            "/efi"
          ]
          ++ lib.optional (c.fileSystems ? "/run/chalkos/outputs") "/run/chalkos/outputs"
        )
        ++ fstabLine name c "/dev" [
          "nosuid"
          "noexec"
        ]
        ++ fstabLine name c "/efi" [
          "fmask=0177"
          "dmask=0077"
        ]
        ++ lib.optional (
          c.boot.kernel.sysctl."fs.protected_fifos" != 2
        ) "the ${name}'s fs.protected_fifos is not 2"
        ++ lib.optional (
          c.boot.kernel.sysctl."fs.protected_regular" != 2
        ) "the ${name}'s fs.protected_regular is not 2";
      failures =
        lib.concatLists (lib.mapAttrsToList mountFailures images)
        ++
          lib.optional (images.plain.chalkos.storage.execPaths != { })
            "the plain image has exec paths: ${toString (lib.attrNames images.plain.chalkos.storage.execPaths)}"
        ++ lib.concatLists (lib.mapAttrsToList unitFailures units)
        ++ lib.optional (
          !lib.elem "chalkos-console" units.plain
        ) "the plain image lacks a unit the check expects of it"
        ++ map (
          unit:
          "mayExec in nix/checks/hardening.nix lists ${unit}, which no image's node modules define without noExec"
        ) stale;
    in
    pkgs.runCommand "chalkos-noexec-mounts" { } ''
      fail() { echo "error: $*" >&2; exit 1; }
      ${lib.concatMapStrings (f: "fail ${lib.escapeShellArg f}\n") failures}
      generator=${withExecPaths.systemd.generators.chalkos-storage}
      for arg in --exec-path /var/lib/acme=exec,suid,nodev /var/lib/acme-dev=exec,nosuid,dev; do
        grep -qaF -- "$arg" $generator || fail "the storage generator of an image with exec paths lacks $arg"
      done
      ! grep -qaF -- --exec-path ${images.plain.systemd.generators.chalkos-storage} \
        || fail "the plain image's storage generator mounts exec paths"
      touch $out
    '';

  # Every unit that chalkos's modules define or change must restrict its capability bounding set, as
  # chalkosLib.sandbox.hardened does, or be in mayRunAsFullRoot with a reason. A unit has the full
  # set if it has no CapabilityBoundingSet, or one that only lists dropped capabilities, ~CAP_....
  #
  # The check's own probe units show that it refuses these cases, including an empty list and a ~
  # after a space, and that it accepts them once they are listed.
  unit-sandbox =
    let
      # The units of chalkos's modules that keep every capability, grouped by reason.
      mayRunAsFullRoot = {
        chalkd = "the node agent: it mounts volumes, lays out and formats disks, enrols TPM2 key slots, writes EFI variables and the ESP and sets the host name";
        chalkos-config = "applies the config recorded on STATE at boot, before the units that read it, and runs the flavor's part of that, which writes where the flavor's services read";
        chalkos-health = "decides the boot's health: it asks chalkd, reads the ESP and EFI variables, records a failed boot on STATE and reboots; the capabilities this takes are not yet tested on a node";
        chalkos-links = "has udev read its rules again and replays the network devices' add events through /sys, which a sandbox's read-only /sys stops; the capabilities this takes are not yet tested on a node";
        chalkos-chrony-dhcp = "runs chronyc, which binds its socket in chronyd's directory, and ignores its failure, so a missing capability would go unnoticed";
        systemd-bless-boot = "systemd's; chalkos names its ESP alone";
      };
      # Whether the unit keeps every capability. An empty list writes no CapabilityBoundingSet= at
      # all, and systemd also recognises a ~ after leading whitespace.
      fullRoot =
        s:
        let
          caps = s.serviceConfig.CapabilityBoundingSet or null;
        in
        caps == null || caps == [ ] || lib.any (c: lib.hasPrefix "~" (lib.trim c)) (lib.toList caps);
      # The failures among the given services of the image called name, according to the table.
      failures =
        table: services: name: units:
        map (
          unit:
          "the ${name}'s ${unit} keeps every capability: give it a CapabilityBoundingSet, as chalkosLib.sandbox.hardened does, or list it in mayRunAsFullRoot in nix/checks/hardening.nix with the reason"
        ) (lib.filter (unit: !(table ? ${unit}) && fullRoot services.${unit}) units);
      stale = lib.filter (
        unit:
        !lib.any (name: lib.elem unit ownUnits.${name} && fullRoot (servicesOf name).${unit}) (
          lib.attrNames ownUnits
        )
      ) (lib.attrNames mayRunAsFullRoot);
      probe = {
        unbound.serviceConfig = { };
        dropping.serviceConfig.CapabilityBoundingSet = "~CAP_SYS_MODULE";
        empty.serviceConfig = self.lib.sandbox.hardened;
        emptyList.serviceConfig.CapabilityBoundingSet = [ ];
        spacedDropping.serviceConfig.CapabilityBoundingSet = [ " ~CAP_SYS_MODULE" ];
        bound.serviceConfig.CapabilityBoundingSet = [ "CAP_NET_ADMIN" ];
      };
      probeFailures = table: failures table probe "probe" (lib.attrNames probe);
      all =
        lib.concatLists (
          lib.mapAttrsToList (name: failures mayRunAsFullRoot (servicesOf name) name) ownUnits
        )
        ++ map (
          unit:
          "mayRunAsFullRoot in nix/checks/hardening.nix lists ${unit}, which no image's modules define with every capability"
        ) stale
        ++
          lib.optional
            (
              map (f: lib.head (lib.splitString ":" f)) (probeFailures { }) != [
                "the probe's dropping keeps every capability"
                "the probe's emptyList keeps every capability"
                "the probe's spacedDropping keeps every capability"
                "the probe's unbound keeps every capability"
              ]
            )
            "the check refuses other probe units than dropping, emptyList, spacedDropping and unbound, or not all four"
        ++ lib.optional (
          probeFailures {
            unbound = "a reason";
            dropping = "a reason";
            emptyList = "a reason";
            spacedDropping = "a reason";
          } != [ ]
        ) "the check refuses the probe's units that mayRunAsFullRoot lists";
    in
    pkgs.runCommand "chalkos-unit-sandbox" { } ''
      fail() { echo "error: $*" >&2; failed=1; }
      ${lib.concatMapStrings (f: "fail ${lib.escapeShellArg f}\n") all}
      [ -z "''${failed:-}" ] || exit 1
      touch $out
    '';
}

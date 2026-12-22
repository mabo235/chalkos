# Checks of what an image build produces, without booting it. The checks of the hardening are in
# hardening.nix.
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
  inherit (checkLib)
    chalkPkgs
    worker
    ;
  testLib = import ../../test/nix/lib.nix {
    inherit lib;
    flakeLib = self.lib;
  };
  examples = fixtures.examples-metal.nixos.config;
in
{
  # Checks the kernel module trees of the test image and of one with the gpu group. A module outside
  # an image's groups must not be in its tree. Out-of-tree modules must bring the in-tree modules
  # they depend on.
  #
  # The build must fail for a module name the kernel does not know, a directory without modules, a
  # module that the image loads but its tree lacks, and a module whose dependency the tree lacks.
  kernel-modules =
    let
      treeOf = nixos: nixos.config.system.build.chalkosKernelModules;
      tree = treeOf worker;
      gpu = treeOf (worker.extendModules { modules = [ { chalkos.kernel.moduleGroups = [ "gpu" ]; } ]; });
      # v4l2loopback depends on videodev, which is in no base group.
      v4l2loopback = worker.extendModules {
        modules = [
          (
            { config, ... }:
            {
              boot.extraModulePackages = [ config.boot.kernelPackages.v4l2loopback ];
              boot.kernelModules = [ "v4l2loopback" ];
            }
          )
        ];
      };
      v4l2loopbackCheck = v4l2loopback.config.system.build.chalkosKernelModulesCheck;
      tool = lib.getExe pkgs.chalkos.kernel-modules;
      full = lib.getOutput "modules" worker.config.boot.kernelPackages.kernel;
      version = worker.config.boot.kernelPackages.kernel.modDirVersion;
      # A package with one out-of-tree module whose modinfo has the given dependencies.
      stub =
        name: modinfo:
        pkgs.runCommandCC "chalkos-${name}" { } ''
          echo >empty.c
          $CC -c empty.c -o empty.o
          printf 'name=${name}\0${modinfo}\0vermagic=${version} SMP preempt mod_unload \0' >modinfo
          mkdir -p $out/lib/modules/${version}/extra
          $OBJCOPY --add-section .modinfo=modinfo --set-section-flags .modinfo=alloc,readonly \
            empty.o $out/lib/modules/${version}/extra/${name}.ko
        '';
      # uvcvideo, a soft dependency, is in no base group either.
      stubWithDependencies = stub "chalkos_stub" "depends=videodev\\0softdep=pre: uvcvideo";
      stubWithMissingDependency = stub "chalkos_stub_missing" "depends=chalkos_no_such_module";
    in
    pkgs.runCommand "chalkos-kernel-modules"
      {
        nativeBuildInputs = [ pkgs.kmod ];
        # The image with v4l2loopback must pass its own check.
        checked = [ v4l2loopbackCheck ];
      }
      ''
        ${checkLib.prelude}
        has() {
          modprobe --config no-config -d "$1" -S ${version} --show-depends "$2" >/dev/null 2>&1
        }
        for module in virtio_net i2c_i801 i2c_dev lpc_ich vmw_balloon ptp_vmw ceph cifs rpcsec_gss_krb5; do
          has ${tree} $module || fail "the worker's tree lacks $module"
        done
        if has ${tree} amdgpu; then fail "the worker's tree holds amdgpu"; fi
        has ${gpu} amdgpu || fail "the gpu group's tree lacks amdgpu"
        # Every image has the base's netfilter and queueing modules.
        for module in nf_tables nft_nat sch_cake act_mirred ifb; do
          has ${tree} $module || fail "the worker's tree lacks $module"
        done

        echo drivers/nvme >directories
        echo chalkos_no_such_module >names
        refuses "the filter of an unknown module" 'unknown kernel module chalkos_no_such_module' ${tool} filter ${full} unknown directories names
        echo drivers/chalkos_no_such_directory >directories
        : >names
        refuses "the filter of a directory without modules" 'no kernel module below drivers/chalkos_no_such_directory' ${tool} filter ${full} empty directories names

        echo amdgpu >loaded
        refuses "the check of a module outside the tree" 'does not hold: amdgpu' ${tool} check ${tree} loaded

        has ${treeOf v4l2loopback} videodev || fail "the tree of an image with v4l2loopback lacks videodev"
        # The tree must contain the out-of-tree modules as real files, because containers that mount
        # it cannot follow links into the store.
        has ${treeOf v4l2loopback} v4l2loopback || fail "the tree of an image with v4l2loopback lacks it"
        for t in ${treeOf v4l2loopback} ${tree}; do
          links=$(find "$t" -type l)
          [ -z "$links" ] || fail "the module tree $t holds links: $links"
        done
        # . stands for every module of the kernel.
        echo . >directories
        : >names
        ${tool} filter ${full} "$PWD/everything" directories names
        [ "$(wc -l <everything/lib/modules/${version}/modules.dep)" = "$(wc -l <${full}/lib/modules/${version}/modules.dep)" ] ||
          fail "the tree of every module holds $(wc -l <everything/lib/modules/${version}/modules.dep) of the kernel's $(wc -l <${full}/lib/modules/${version}/modules.dep)"
        rm -r everything
        echo drivers/nvme >directories
        ${tool} filter ${full} "$PWD/stubbed" directories names ${stubWithDependencies}
        has stubbed chalkos_stub || fail "the out-of-tree module is missing from the tree"
        has stubbed videodev || fail "the dependency of an out-of-tree module is missing"
        has stubbed uvcvideo || fail "the soft dependency of an out-of-tree module is missing"
        refuses "the filter of an out-of-tree module whose dependency the kernel lacks" 'chalkos_stub_missing depends on chalkos_no_such_module' \
          ${tool} filter ${full} missing directories names ${stubWithMissingDependency}
        : >loaded
        refuses "the check of a module whose dependency the tree lacks" 'chalkos_stub depends on videodev' ${tool} check ${stubWithDependencies} loaded
        grep -q 'to chalkos.kernel.extraModules' refused.log || fail "the error does not say how to fix it: $(cat refused.log)"
        touch $out
      '';

  # The first initrd in the test image's UKI is an uncompressed archive with the module policy. Its
  # file etc/chalkos/module-policy has the policy with the store's root hash, padded with NULs to
  # modulepolicy.SlotSize. It stays unsigned until chalkbuild sign signs it.
  module-policy =
    let
      c = worker.config;
      uki = "${c.system.build.uki}/${c.system.boot.loader.ukiFile}";
    in
    pkgs.runCommand "chalkos-module-policy"
      {
        nativeBuildInputs = [
          pkgs.binutils
          pkgs.cpio
          pkgs.jq
        ];
        inherit (c.system.build) chalkosModulePolicy;
        passAsFile = [ "chalkosModulePolicy" ];
      }
      ''
        fail() { echo "error: $*" >&2; exit 1; }
        objcopy --dump-section .initrd=initrd.bin ${uki} uki.copy
        last=$(cpio -t --quiet < initrd.bin | tail -n 1)
        [ "$last" = etc/chalkos/module-policy ] || fail "the UKI's first archive ends with $last"
        cpio -i --quiet --to-stdout etc/chalkos/module-policy < initrd.bin > slot
        [ "$(stat -c %s slot)" = 16384 ] || fail "the policy's file is $(stat -c %s slot) bytes"
        root=$(jq -r '[.[] | .roothash // empty] | first' ${c.system.build.image}/repart-output.json)
        sed "s/@ROOT_HASH@/$root/" $chalkosModulePolicyPath > want
        tr -d '\0' < slot > got
        cmp got want || fail "the UKI's policy is not the image's"
        touch $out
      '';

  # The test images on each platform and the installer stay within the size limits in
  # testing/image-sizes.nix and have no Python in their closures. For an image over a limit, the
  # check lists the largest paths of its system's closure. It reads them from closureInfo, because
  # the build has no Nix daemon to ask.
  #
  # It also runs the images' own fit check on the test image, and compares the measured size of each
  # image with that of package verity, which an upgrade uses.
  image-size =
    let
      inherit (pkgs.chalkos) veritysize;
      ceilings = import ../testing/image-sizes.nix;
      measure =
        name: config: ceiling:
        let
          image = config.system.build.image;
        in
        lib.escapeShellArgs [
          name
          "${image}/${config.image.fileName}"
          "${image}/repart-output.json"
          "${config.system.build.uki}/${config.system.boot.loader.ukiFile}"
          (pkgs.closureInfo { rootPaths = [ config.system.build.toplevel ]; })
          ceiling.storeData
          ceiling.hashTree
          ceiling.uki
        ];
      images = lib.mapAttrsToList (name: measure name testing.${name}.nixos.config) ceilings.images;
      test = testing.test-metal.nixos.config;
      testImage = "${test.system.build.image}/${test.image.fileName}";
      testPartitions = "${test.system.build.image}/repart-output.json";
      testUKI = "${test.system.build.uki}/${test.system.boot.loader.ukiFile}";
    in
    pkgs.runCommand "chalkos-image-size"
      {
        nativeBuildInputs = [
          pkgs.chalkos.image-size
          veritysize
        ];
      }
      ''
        mib() { awk -v b="$1" 'BEGIN { printf "%.1f MiB", b / 1048576 }'; }
        failed=0
        check() {
          local name=$1 raw=$2 partitions=$3 uki=$4 closure=$5 sizes verity data hash over=()
          local -A ceiling=([storeData]=$6 [hashTree]=$7 [uki]=$8)
          # Python takes over 100 MiB. Any package that references it brings it in, as python3-3.x,
          # python3-minimal and so on, or as a Python package, python3.x-*.
          if grep -E -- '-python3[.-]' "$closure/store-paths" >python; then
            echo "error: $name's closure holds Python: $(cat python)" >&2
            failed=1
          fi
          sizes=$(chalkos-image-size measure "$raw" "$partitions")
          verity=$(veritysize "$raw" "$partitions")
          if [[ $verity != "$sizes" ]]; then
            echo "error: $name: chalkos-image-size measures $sizes bytes of data and hash tree, package verity $verity" >&2
            failed=1
          fi
          read -r data hash <<<"$sizes"
          local -A size=([storeData]=$data [hashTree]=$hash [uki]=$(stat -L -c %s "$uki"))
          for part in storeData hashTree uki; do
            # A limit may be a fraction of a MiB, which Nix prints as 2.200000.
            echo "$name: $part $(mib "''${size[$part]}") of at most $(awk -v c="''${ceiling[$part]}" 'BEGIN { printf "%g", c }') MiB"
            if awk -v size="''${size[$part]}" -v ceiling="''${ceiling[$part]}" \
              'BEGIN { exit !(size > ceiling * 1048576) }'; then
              over+=("$part")
            fi
          done
          if [[ ''${#over[@]} != 0 ]]; then
            echo "error: $name is over its ceiling in ''${over[*]} (nix/testing/image-sizes.nix); the largest paths of its closure:" >&2
            # The format of closureInfo's registration: a path, its hash, its size, its deriver, the
            # number of its references and the references.
            awk 'step == 0 { path = $0; step = 1; next }
              step == 1 { step = 2; next }
              step == 2 { size = $0; step = 3; next }
              step == 3 { step = 4; next }
              step == 4 { refs = $0; print size, path; step = refs > 0 ? 5 : 0; next }
              step == 5 { if (--refs == 0) step = 0 }' "$closure/registration" |
              sort -rn | awk 'NR <= 20' | while read -r bytes path; do echo "  $(mib "$bytes") $path"; done >&2
            failed=1
          fi
        }
        ${lib.concatMapStrings (args: "check ${args}\n") images}
        check ${measure "installer" testing.installer.nixos.config ceilings.installer}

        # An image over a limit must fail the check and list the largest paths of its closure.
        if (
          failed=0
          check ${
            measure "test" test {
              storeData = 1;
              hashTree = 1;
              uki = 1;
            }
          }
          exit "$failed"
        ) >/dev/null 2>errors; then
          echo "error: the test image passed ceilings of 1 MiB" >&2
          failed=1
        fi
        grep -q "(nix/testing/image-sizes.nix); the largest paths of its closure" errors && grep -q "MiB /nix/store/" errors || {
          cat errors >&2
          failed=1
        }

        # The fit check of every image build must refuse a store, a hash tree or UKIs that leave too
        # little room.
        if chalkos-image-size fits test ${testImage} ${testPartitions} ${testUKI} 3 64M 64M 256M 2>errors; then
          echo "error: the fit check passed a store larger than its slot" >&2
          failed=1
        fi
        grep -q "the store's data takes" errors || { cat errors >&2; failed=1; }
        if chalkos-image-size fits test ${testImage} ${testPartitions} ${testUKI} 3 2G 1M 256M 2>errors; then
          echo "error: the fit check passed a hash tree larger than its partition" >&2
          failed=1
        fi
        grep -q "the store's hash tree takes" errors || { cat errors >&2; failed=1; }
        if chalkos-image-size fits test ${testImage} ${testPartitions} ${testUKI} 3 2G 64M 100M 2>errors; then
          echo "error: the fit check passed UKIs larger than the ESP" >&2
          failed=1
        fi
        grep -q "3 UKIs of" errors || { cat errors >&2; failed=1; }
        chalkos-image-size fits test ${testImage} ${testPartitions} ${testUKI} 3 2G 64M 256M

        if [[ $failed != 0 ]]; then exit 1; fi
        touch $out
      '';

  # nixos-init reads an image's bootspec in the initrd to find /etc. The bootspec must have no
  # initrd, and the UKI on the ESP as its kernel, because the store has neither the kernel nor the
  # initrd.
  bootspec =
    let
      bootJSON = "${worker.config.system.build.toplevel}/boot.json";
    in
    pkgs.runCommand "chalkos-bootspec" { nativeBuildInputs = [ pkgs.jq ]; } ''
      jq -e '."org.nixos.bootspec.v1" | (has("initrd") | not) and (.kernel | startswith("/efi/"))' \
        ${bootJSON} >/dev/null || {
        echo "error: the bootspec names an initrd or a kernel off the ESP:" >&2
        cat ${bootJSON} >&2
        exit 1
      }
      touch $out
    '';

  # An image only builds if its rules compile and read declared facts, and its effects act on units
  # it defines. The test image's Greeting and the examples' Rack and Hardware cover extension kinds
  # with their own rules, facts, effects and outputs.
  #
  # The check of an image must fail for a rule or an effect's rule that does not compile, a rule
  # that reads an undeclared fact, an effect on a missing unit and a diagnostic whose regex does not
  # compile. image-tests renders the images' outputs.
  rules =
    let
      build = modules: (testLib.worker modules).system.build;
      examplesBuild = examples.system.build;
      demo = rule: {
        chalkos.kinds.Demo = {
          group = "demo.example.org";
          version = "v1alpha1";
          rules = [
            {
              inherit rule;
              message = "a demo";
            }
          ];
        };
      };
      broken = build [ (demo "documents ==") ];
      undeclared = build [ (demo "facts.missing == null") ];
      brokenEffect = build [
        {
          systemd.services.bird.serviceConfig.ExecStart = "/bin/true";
          chalkos.effects.bird = {
            when = "config ==";
            restart = [ "bird.service" ];
          };
        }
      ];
      undefinedUnit = build [
        {
          chalkos.effects.bird = {
            when = "true";
            restart = [ "bird.service" ];
          };
        }
      ];
      # A diagnostic with a pattern that Go's regexp cannot compile. The evaluation cannot detect
      # this.
      brokenDiagnostic = build [
        (
          { pkgs, ... }:
          {
            chalkos.diagnostics.broken = {
              description = "A diagnostic whose pattern does not compile.";
              command = [
                "${pkgs.iproute2}/bin/ip"
                "route"
                "show"
                "table"
                "{table}"
              ];
              parameters.table = {
                type = "pattern";
                regex = "^[a-z$";
                description = "A table.";
              };
            };
          }
        )
      ];
    in
    pkgs.runCommand "chalkos-rules"
      {
        nativeBuildInputs = [
          pkgs.chalkos.chalkos-rules
          pkgs.jq
        ];
        checked = [
          testing.test-metal.nixos.config.system.build.chalkosRulesCheck
          examplesBuild.chalkosRulesCheck
        ];
      }
      ''
        ${checkLib.prelude}
        chalkos-rules check ${examplesBuild.chalkosRulesImage} | grep -q rackSurvey
        # refused <image> <message>: the check of the image's files must fail with the message.
        refused() { refuses "chalkos-rules check $1" "$2" chalkos-rules check "$1"; }
        refused ${broken.chalkosRulesImage} 'Demo: rule "documents ==": ERROR: <input>:1:13: Syntax error'
        refused ${undeclared.chalkosRulesImage} 'Demo: rule "facts.missing == null" reads facts.missing, which the image does not declare'
        refused ${brokenEffect.chalkosRulesImage} 'effect bird: rule "config ==": ERROR: <input>:1:10: Syntax error'
        refused ${undefinedUnit.chalkosRulesImage} 'effect bird: the image defines no unit bird.service'
        refused ${brokenDiagnostic.chalkosRulesImage} 'diagnostic broken: parameter table: its regex: error parsing regexp: missing closing ]'
        # The check of chrony's output must accept the servers its template renders. It must refuse
        # a line that chronyd cannot parse and one that is not allowed in a sourcedir file.
        mapfile -t check < <(jq -r '.chrony.check[]' ${testing.test-metal.nixos.config.system.build.chalkosOutputs})
        mkdir chrony
        printf 'server a.example iburst nts\nserver 10.0.0.1 iburst port 12300\n' >chrony/servers.sources
        OUT=$PWD/chrony "''${check[@]}" </dev/null
        for bad in 'server a.example iburst bogus' 'pool a.example iburst' 'server a.example iburst nts maxpoll'; do
          printf '%s\n' "$bad" >chrony/servers.sources
          refuses "chrony's check of $bad" "" env OUT=$PWD/chrony "''${check[@]}" </dev/null
        done
        touch $out
      '';

  # Runs the tests in chalkos.tests of the test image and of the image with the examples'
  # extensions, like nix flake check does. The networkd, chrony, Greeting and Hardware examples must
  # render and pass the outputs' checks and the validators.
  image-tests = pkgs.linkFarm "chalkos-image-tests" (
    lib.mapAttrs (_: c: c.system.build.chalkosTests) {
      test = testing.test-metal.nixos.config;
      # The test image with a descriptor and orchestration tests.
      orchestration =
        (testing.test-metal.nixos.extendModules {
          modules = [ ../../modules/testing/orchestration.nix ];
        }).config;
      inherit examples;
    }
  );

  # An image directory describes itself and has the schemas of its kinds. An image whose bootstrapCA
  # is a leaf certificate must fail to build, because chalkd would refuse it at every boot.
  image-contract =
    let
      leaf = pkgs.runCommand "leaf.pem" { nativeBuildInputs = [ pkgs.openssl ]; } ''
        openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes -keyout /dev/null \
          -subj /CN=leaf -days 1 -addext basicConstraints=critical,CA:FALSE -out $out
      '';
      refused =
        pkgs.testers.testBuildFailure
          (self.lib.mkImage {
            name = "leaf-metal";
            platform = "metal";
            bootstrapCA = leaf;
          }).nixos.config.environment.etc."chalkos/bootstrap-ca.pem".source;
    in
    pkgs.runCommand "chalkos-image-contract"
      {
        nativeBuildInputs = [
          pkgs.jq
          pkgs.util-linux
          pkgs.mtools
        ];
      }
      ''
        grep -q 'not a CA certificate' ${refused}/testBuildFailure.log || {
          echo "error: an image whose bootstrapCA is a leaf certificate built" >&2
          exit 1
        }
        dir=${chalkPkgs.test-image}
        jq -e '
          .schemaVersion == 0
          and .id == "chalkos"
          and (has("version") | not)
          and .revision == null
          and .tag == null
          and .name == "test-metal"
          and .platform == "metal"
          and (.rootHash | test("^[0-9a-f]{64}$"))
          and (has("kinds") | not)
        ' $dir/metadata.json
        # The test image has the fixture hook program as the chalktest flavor. Its directory has the
        # checked hook table and the descriptor, with the flavor's status hooks and the operation
        # greet, which calls echo.
        jq -e '.flavor == "chalktest" and (.hooks | keys) == ["agent-dial", "agent-status", "check-delivery", "echo", "material-digest", "peek", "refuse", "settle", "status", "status-admin", "token"]
          and .hooks["status-admin"].role == "admin" and .hooks["material-digest"].materials == ["chalktestToken"]' \
          $dir/hooks.json >/dev/null || {
          echo "error: the test image's hooks.json is not the chalktest fixture's" >&2
          exit 1
        }
        jq -e '.flavor == "chalktest" and .commands.names == ["chalktest", "ct"]
          and .operations.greet.steps[0].hook == "echo"
          and .operations.greet.steps[0].args.message == "args.text"
          and .status == {"hook": "status", "admin": "status-admin"}' $dir/orchestration.json >/dev/null || {
          echo "error: the test image's orchestration.json does not give the chalktest flavor's greet and status hooks" >&2
          exit 1
        }
        # metadata.json has the image's Bootstrap CAs: the test cluster's CA and the test Bootstrap
        # CA.
        jq -e --rawfile cas ${chalkPkgs.test-secrets}/bootstrap-ca.pem \
          '.bootstrapCA == $cas' $dir/metadata.json
        # Slot A's labels contain the store's root hash, in the raw image and in repart-output.json.
        # The image boots its UKI as generation 1.
        id=$(jq -r '.rootHash[0:16]' $dir/metadata.json)
        want='["store-verity_'$id'","store_'$id'"]'
        sfdisk --json $dir/chalkos.raw | jq -e --argjson want "$want" \
          '[.partitiontable.partitions[].name | select(startswith("store"))] == $want' >/dev/null || {
          echo "error: slot A of chalkos.raw is not labelled $want" >&2
          exit 1
        }
        jq -e --argjson want "$want" '[.[].label | select(startswith("store"))] == $want' $dir/repart-output.json >/dev/null || {
          echo "error: repart-output.json does not label slot A $want" >&2
          exit 1
        }
        esp=$(jq -r '.[] | select(.type == "esp") | .offset' $dir/repart-output.json)
        MTOOLS_SKIP_CHECK=1 mdir -b -i "$dir/chalkos.raw@@$esp" ::/EFI/Linux | grep -qi '/chalkos_1\.efi *$' || {
          echo "error: the image's ESP holds no /EFI/Linux/chalkos_1.efi" >&2
          exit 1
        }
        test -f $dir/schemas/networkd.chalkos.dev_v1alpha1_Network.json
        # The directory has the facts of the image's flavor and the material it declares,
        # chalktest's token.
        jq -e '. == {"image": "test"}' $dir/flavor-facts.json
        jq -e '.apiVersion == "secrets.chalkos.dev/v1alpha1" and .flavor == "chalktest" and .materials == {"chalktestToken": {"type": "random", "bytes": 32}}' $dir/secrets.json
        touch $out
      '';

  # The test image's OCI layout has one manifest of the chalkos artifact type.
  #
  # - Its header has the root hash and the platform of the image directory.
  # - Its layers are the image's parts and the contract, in order.
  # - Its annotations are those in metadata.json.
  # - Its contract has the directory's metadata.json.
  image-oci = pkgs.runCommand "chalkos-image-oci" { nativeBuildInputs = [ pkgs.jq ]; } ''
    l=${chalkPkgs.test-image-oci}
    dir=${chalkPkgs.test-image}
    blob() { echo "$l/blobs/sha256/''${1#sha256:}"; }
    jq -e '.manifests | length == 1' $l/index.json
    m=$(blob "$(jq -r '.manifests[0].digest' $l/index.json)")
    jq -e '
      .artifactType == "application/vnd.chalkos.image.v1"
      and .config.mediaType == "application/vnd.chalkos.image.header.v1+json"
      and [.layers[].mediaType] == [
        "application/vnd.chalkos.image.store.v1",
        "application/vnd.chalkos.image.hash-tree.v1",
        "application/vnd.chalkos.image.uki.v1",
        "application/vnd.chalkos.image.boot-loader.v1",
        "application/vnd.chalkos.image.contract.v1.tar"
      ]' $m
    jq -e --slurpfile md $dir/metadata.json '
      .annotations == $md[0].annotations
      and .annotations == {"org.opencontainers.image.source": "https://github.com/chalkos-dev/chalkos"}
    ' $m
    jq -e --slurpfile md $dir/metadata.json '
      .imageId == "chalkos" and .architecture == "x86-64"
      and .rootHash == $md[0].rootHash and .platform == $md[0].platform
    ' "$(blob "$(jq -r '.config.digest' $m)")"
    tar -xOf "$(blob "$(jq -r '.layers[4].digest' $m)")" metadata.json | cmp - $dir/metadata.json
    touch $out
  '';
}

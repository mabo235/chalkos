# e2eCheck runs end-to-end tests as a check. The tests are a Go test program that boots images in
# chalklab VMs through pkg/lab/labtest. The check runs it in a build with KVM and sets the variables
# labtest reads. chalkos and its flavors use it for their e2e checks.
{
  defaultNixpkgs,
  overlay,
}:
let
  runTests = import ./run-tests.nix;
in
{
  # A check called name that runs the tests matching run.
  #
  # The test program comes from one of:
  #
  # - program: a compiled Go test program, the output of go test -c, as a package with
  #   meta.mainProgram.
  # - goPackage: a flavor's own buildGoModule package. The check compiles package from its source with
  #   its vendored modules, so the flavor needs only one vendorHash.
  # - src and vendorHash: the Go module to compile package from.
  #
  # The other arguments:
  #
  # - images: image directories by the variable that points to each.
  # - secrets: the test secrets file. labtest.Setup links it as secrets.json into its copy of the
  #   fixtures, where a Cluster can refer to it.
  # - fixtures: the directory for CHALKLAB_FIXTURES, with the labs and images.json.
  # - tools: additional packages for the build's PATH.
  # - vars: additional environment variables.
  e2eCheck =
    {
      name,
      run,
      secrets,
      program ? null,
      goPackage ? null,
      src ? null,
      vendorHash ? null,
      package ? "./test/e2e",
      images ? { },
      fixtures ? null,
      tools ? [ ],
      vars ? { },
      timeout ? "60m",
      system ? "x86_64-linux",
      pkgs ? defaultNixpkgs.legacyPackages.${system}.extend overlay,
    }:
    let
      inherit (pkgs) lib;
      # Replaces the build of a Go package by go test -c.
      testProgram = {
        doCheck = false;
        buildPhase = ''
          runHook preBuild
          go test -c -o e2e-tests ${package}
          runHook postBuild
        '';
        installPhase = ''
          runHook preInstall
          install -Dm755 e2e-tests $out/bin/e2e-tests
          runHook postInstall
        '';
        meta.mainProgram = "e2e-tests";
      };
      tests =
        if program != null then
          program
        else if goPackage != null then
          goPackage.overrideAttrs (testProgram // { pname = "${name}-tests"; })
        else
          (pkgs.buildGoModule.override { inherit (pkgs.chalkos) go; }) (
            testProgram
            // {
              pname = "${name}-tests";
              version = "0";
              inherit src vendorHash;
            }
          );
    in
    pkgs.runCommand name
      (
        {
          requiredSystemFeatures = [ "kvm" ];
          # Headless QEMU, the VMs' TPMs, and a switch with port forwards for their network.
          nativeBuildInputs = lib.unique (
            [
              pkgs.qemu_test
              pkgs.swtpm
              pkgs.vde2
              pkgs.socat
            ]
            ++ tools
          );
          CHALKLAB_OVMF_CODE = "${pkgs.OVMFFull.fd}/FV/OVMF_CODE.fd";
          CHALKLAB_OVMF_VARS = "${pkgs.OVMFFull.fd}/FV/OVMF_VARS.fd";
          CHALKLAB_CHALKCTL = lib.getExe pkgs.chalkos.chalkctl;
          CHALKLAB_CHALKLAB = lib.getExe pkgs.chalkos.chalklab;
          CHALKLAB_SECRETS = "${secrets}";
        }
        // lib.optionalAttrs (fixtures != null) { CHALKLAB_FIXTURES = "${fixtures}"; }
        // lib.mapAttrs (_: dir: "${dir}") images
        // vars
      )
      ''
        export HOME=$TMPDIR
        # The secrets file is in the read-only store, so write the run files to the build's
        # directory.
        export CHALKOSRUNSDIR=$TMPDIR/runs
        ${runTests "${lib.getExe tests} -test.v -test.run '${run}' -test.timeout ${timeout}"}
        touch $out
      '';
}

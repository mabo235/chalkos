{
  pkgs,
  self,
  testing,
  docs,
  ...
}:
let
  inherit (pkgs) lib;
  testEnv = import ../testing/env.nix { inherit pkgs self; };

  # Sets the vendorHash of the Go programs after a change of go.mod or go.sum; see
  # update-vendor-hash.sh. It uses the nix on the caller's PATH.
  updateVendorHash = pkgs.writeShellApplication {
    name = "update-vendor-hash";
    runtimeInputs = [
      pkgs.coreutils
      pkgs.gnugrep
      pkgs.gnused
    ];
    text = builtins.readFile ./update-vendor-hash.sh;
  };

  # Runs govulncheck on the Go code. It is built with the Go release in go.mod, whose standard
  # library it also checks. It only fails on a vulnerability that chalkos's code calls. It needs
  # vuln.go.dev and the module proxy, so it runs on the host and is not a check. Arguments replace
  # the default packages ./....
  govulncheck = pkgs.writeShellApplication {
    name = "chalkos-govulncheck";
    runtimeInputs = [
      pkgs.chalkos.go
      pkgs.chalkos.go.tools.govulncheck.latest
    ];
    text = ''
      if [ ! -f go.mod ]; then
        echo "chalkos-govulncheck: run it in the repository's root, where go.mod is" >&2
        exit 1
      fi
      if [ "$#" -eq 0 ]; then
        set -- ./...
      fi
      exec govulncheck "$@"
    '';
  };

  # Runs the test image of the container platform in Docker, which the Nix sandbox cannot do.
  # --privileged runs it privileged, and compares the host's core pattern and watchdogs before and
  # after. Further arguments go to the test program.
  containerTest = pkgs.writeShellApplication {
    name = "chalkos-container-test";
    text = ''
      if [ "''${1:-}" = --privileged ]; then
        export CHALKOS_CONTAINER_PRIVILEGED=1
        shift
      fi
      export CHALKOS_CONTAINER_IMAGE=${testing.containerImage}
      export CHALKLAB_CHALKCTL=${lib.getExe self.packages.${pkgs.stdenv.hostPlatform.system}.chalkctl}
      export CHALKLAB_SECRETS=${testEnv.e2e.secrets}
      exec ${lib.getExe pkgs.chalkos.chalkos-container-e2e} -test.v -test.timeout 20m "$@"
    '';
  };
in
{
  chalklab = {
    type = "app";
    program = lib.getExe pkgs.chalkos.chalklab;
    meta.description = "Run a chalkos cluster's nodes as QEMU virtual machines on this machine";
  };
  container-test = {
    type = "app";
    program = lib.getExe containerTest;
    meta.description = "Run the container platform's test image in Docker, unprivileged or with --privileged";
  };
  docgen = {
    type = "app";
    program = lib.getExe docs.write;
    meta.description = "Write the documentation pages generated from the code into the working tree";
  };
  docs-serve = {
    type = "app";
    program = lib.getExe docs.serve;
    meta.description = "Serve the documentation from the working tree while it is edited";
  };
  generate = {
    type = "app";
    program = lib.getExe pkgs.chalkos.chalkos-generate;
    meta.description = "Write the deepcopy code of the Kubernetes API types into the working tree";
  };
  govulncheck = {
    type = "app";
    program = lib.getExe govulncheck;
    meta.description = "Check the Go code for known vulnerabilities that it calls";
  };
  update-vendor-hash = {
    type = "app";
    program = lib.getExe updateVendorHash;
    meta.description = "Set the vendorHash of the Go programs after a change of go.mod or go.sum";
  };
}

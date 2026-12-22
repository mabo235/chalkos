# Shared by the flake checks: the test images and their environment, and builders for checks that
# run a node's units, validate a directory of YAML or report evaluation tests.
{
  pkgs,
  self,
  testing,
}:
let
  inherit (pkgs) lib;
  chalkPkgs = self.packages.${pkgs.stdenv.hostPlatform.system};
  # The test image whose units the unit checks run.
  worker = testing.test-kvm.nixos;

  # Runs the script as root in its own user and network namespaces, so that the units' scripts run
  # as on a node:
  #
  # - run/ and var/ of the build directory are /run and /var.
  # - /etc has only the worker's schemas and the root user, and nothing from the host.
  #
  # chalkcfg reads the documents that the script writes below /run/chalkos/config.
  onNode = script: ''
    mkdir -p run/chalkos/config var etc/chalkos
    echo 'root:x:0:0:root:/:/bin/sh' >etc/passwd
    echo 'root:x:0:' >etc/group
    printf '127.0.0.1 localhost\n::1 localhost\n' >etc/hosts
    ln -s ${worker.config.environment.etc."chalkos/schemas".source} etc/chalkos/schemas
    bwrap --unshare-user --uid 0 --gid 0 --unshare-net --cap-add ALL \
      --ro-bind /nix /nix --ro-bind /bin /bin --dev /dev --bind /proc /proc --tmpfs /tmp \
      --ro-bind "$PWD/etc" /etc --bind "$PWD/run" /run --bind "$PWD/var" /var \
      --bind "$PWD" "$PWD" --chdir "$PWD" ${lib.getExe script}
  '';

  # Functions for a check's script:
  #
  # - fail <message>: reports the error and fails the check. If the script defines a function debug, it
  #   runs first, to print what explains the failure.
  # - retry <tries> <message> <command>...: runs the command until it succeeds, at most tries times,
  #   0.1 seconds apart. If it never succeeds, the check fails with the message. With an empty message
  #   it returns 1 instead, and the caller must test the result.
  # - refuses <what> <pattern> <command>...: the command must fail, and its output must contain the
  #   fixed text pattern, unless that is empty. what describes the command. The output stays in
  #   refused.log.
  prelude = ''
    fail() {
      echo "error: $*" >&2
      if declare -F debug >/dev/null; then debug; fi
      exit 1
    }
    retry() {
      local tries=$1 message=$2 try
      shift 2
      for ((try = 1; try <= tries; try++)); do
        if "$@"; then return 0; fi
        if ((try < tries)); then sleep 0.1; fi
      done
      if [ -n "$message" ]; then fail "$message"; fi
      return 1
    }
    refuses() {
      local what=$1 pattern=$2
      shift 2
      if "$@" >refused.log 2>&1; then fail "$what accepted it"; fi
      [ -z "$pattern" ] || grep -qF -- "$pattern" refused.log || fail "$what refused it without $pattern: $(cat refused.log)"
    }
  '';
in
{
  inherit
    chalkPkgs
    prelude
    worker
    ;
  testEnv = import ../testing/env.nix { inherit pkgs self; };

  runTests = import ../../lib/run-tests.nix;

  # A check that runs a test script as on a node, with the given tools on its PATH. The script is
  # checked with shellcheck and runs with errexit, nounset and pipefail. It may use the functions of
  # prelude and:
  #
  # - document <group> <Kind> <name> <spec>: writes a v1alpha1 config document with the JSON spec to
  #   the place where chalkd delivers it.
  # - stub <name>: creates the sh script stub/<name> from standard input.
  unitCheck =
    name: runtimeInputs: text:
    pkgs.runCommand "chalkos-${name}" { nativeBuildInputs = [ pkgs.bubblewrap ]; } ''
      ${onNode (
        pkgs.writeShellApplication {
          name = "chalkos-${name}-test";
          inherit runtimeInputs;
          text =
            prelude
            + ''
              document() {
                local dir=/run/chalkos/config/$1/$2
                mkdir -p "$dir"
                printf '{"apiVersion":"%s/v1alpha1","kind":"%s","metadata":{"name":"%s"},"spec":%s}\n' \
                  "$1" "$2" "$3" "$4" >"$dir/$3.json"
              }
              stub() {
                mkdir -p stub
                {
                  echo '#!/bin/sh'
                  cat
                } >"stub/$1"
                chmod +x "stub/$1"
              }
            ''
            + text;
        }
      )}
      touch $out
    '';

  # A check that copies the directory, links the given image directories into it by their relative
  # paths, and runs the command there, by default chalkctl validate.
  validateDirectory =
    {
      name,
      src,
      images,
      command ? "chalkctl validate",
    }:
    pkgs.runCommand "chalkos-${name}" { nativeBuildInputs = [ pkgs.chalkos.chalkctl ]; } ''
      cp -r ${src} tree
      chmod -R u+w tree
      ${lib.concatStrings (
        lib.mapAttrsToList (link: image: ''
          mkdir -p "$(dirname tree/${link})"
          ln -s ${image} tree/${link}
        '') images
      )}
      cd tree
      ${command}
      touch $out
    '';

  # A check for tests in the form of lib.runTests: each test* attribute has an expr and an expected
  # value. If a test fails, the check's build fails and lists it. The evaluation still succeeds, so
  # the other checks of the same nix build are built.
  #
  # A test whose comparison throws fails too. builtins.tryEval only catches throw and assert, so any
  # other error, such as a missing attribute, still fails the evaluation.
  evalTests =
    name: description: tests:
    let
      shown =
        value:
        let
          r = builtins.tryEval (lib.generators.toPretty { } value);
        in
        if r.success then r.value else "<throws>";
      failed = lib.concatLists (
        lib.mapAttrsToList (
          test: t:
          let
            r = builtins.tryEval (t.expr == t.expected);
          in
          lib.optional (lib.hasPrefix "test" test && !(r.success && r.value)) (
            if r.success then
              "${test}:\n  expected: ${shown t.expected}\n  result: ${shown t.expr}"
            else
              "${test}: the expression throws"
          )
        ) tests
      );
    in
    pkgs.runCommand "chalkos-${name}-tests"
      {
        # Drop the string context: the values are only shown and must not be built.
        report = builtins.unsafeDiscardStringContext (
          lib.optionalString (
            failed != [ ]
          ) "${description} tests failed:\n${lib.concatStringsSep "\n" failed}\n"
        );
        passAsFile = [ "report" ];
      }
      ''
        if [ -s "$reportPath" ]; then
          cat "$reportPath" >&2
          exit 1
        fi
        touch $out
      '';
}

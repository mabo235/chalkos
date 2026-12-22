# Test-only, for the install test: a config kind, an output rendered from it and a unit that reads
# both.
#
# - A Greeting has a message and a token from a Secret.
# - The output greeting is rendered from a template and has the message and the name of the token's
#   credential. chalkd restarts the unit when it changes, or when the token's Secret changes.
# - The unit chalktest-greeting logs the message and the start of the token's SHA-256. It is granted
#   the kind to get the credential.
# - The Greeting's rules refuse a message that is too long for one log line. They also refuse a new
#   message while the fact greetingLock has one; no test writes its file. The image's rules check
#   compiles these rules.
# - The output's check refuses a message with several lines, fails outside an unprivileged sandbox,
#   and checks an nftables table in its own user and network namespace.
# - The validator greeting refuses a message in capitals, which the schema and chalkctl accept.
#
# The tests render the examples in greeting-examples.
{
  chalkosLib,
  config,
  lib,
  pkgs,
  ...
}:
{
  chalkos.kinds.Greeting = {
    group = "greeting.example.org";
    version = "v1alpha1";
    rules = [
      {
        rule = "documents.all(n, size(documents[n].spec.message) <= 120)";
        message = "a Greeting's message fits one log line: at most 120 characters";
      }
    ];
    spec = {
      message = chalkosLib.mkOption {
        type = lib.types.nonEmptyStr;
        description = "What the unit logs.";
        rules = [
          {
            rule = "facts.greetingLock == null || self == oldSelf";
            messageExpression = ''"the message is locked to " + facts.greetingLock.message + " while /run/chalktest-greeting-lock.json exists"'';
          }
        ];
      };
      token = lib.mkOption {
        type = chalkosLib.types.secretRef;
        description = "A secret the unit reads as a credential.";
      };
    };
  };
  chalkos.facts.greetingLock.file = "/run/chalktest-greeting-lock.json";
  # A node has at most one Greeting. The file has its message and its token's credential, one per
  # line, and is empty without a Greeting.
  chalkos.outputs.greeting = {
    inputs = [ "Greeting" ];
    render = chalkosLib.render.template ./greeting.tmpl;
    # A custom program, as an extension may write one. The checks of chalkosLib.check do not probe
    # the sandbox.
    check = pkgs.writeShellScript "chalktest-greeting-check" ''
      set -e
      PATH=${
        lib.makeBinPath [
          pkgs.coreutils
          pkgs.gnugrep
        ]
      }
      lines=$(wc -l < "$OUT/greeting")
      [ "$lines" -eq 0 ] || [ "$lines" -eq 2 ]
      # The sandbox must have no root, no capabilities and no STATE.
      [ "$(id -u)" -ne 0 ]
      grep -q '^CapEff:[[:space:]]*0*$' /proc/self/status
      [ ! -e /state/chalkd ]
      # A check may use netlink in its own user and network namespace, as nft --check does.
      echo 'table inet greeting { }' | ${pkgs.util-linux}/bin/unshare --map-root-user --net ${pkgs.nftables}/bin/nft --check --file -
    '';
  };
  # Refuses a message in capitals, and fails outside an unprivileged sandbox without STATE. The
  # tests run it on the examples.
  chalkos.validators.greeting = {
    inputs = [ "Greeting" ];
    program = pkgs.writeShellScript "chalktest-greeting-validate" ''
      set -e
      [ "$(${pkgs.coreutils}/bin/id -u)" -ne 0 ]
      [ ! -e /state/chalkd ]
      exec ${lib.getExe pkgs.jq} -c '{refusals: [.documents.Greeting[] | select(.spec.message | test("^[A-Z !]+$")) | {kind, name: .metadata.name, path: "spec.message", message: "the message shouts; write it in lower case"}]}'
    '';
  };
  chalkos.tests = chalkosLib.exampleTests "greeting" ./greeting-examples;
  chalkos.effects.chalktest-greeting = chalkosLib.restartOn { outputs = [ "greeting" ]; } [
    "chalktest-greeting.service"
  ];
  systemd.services.chalktest-greeting = {
    description = "Log the node's Greeting for chalklab tests";
    wantedBy = [ "multi-user.target" ];
    # Gives the unit the token's credential.
    chalkos.kinds = [ "Greeting" ];
    serviceConfig = {
      Type = "oneshot";
      # Keeps the unit active after it ran, so that chalkd's try-restart runs it again.
      RemainAfterExit = true;
      ExecStart = lib.getExe (
        pkgs.writeShellApplication {
          name = "chalktest-greeting";
          runtimeInputs = [ pkgs.coreutils ];
          text = ''
            file=${config.chalkos.outputs.greeting.dir}/greeting
            [[ -s $file ]] || exit 0
            { read -r message; read -r credential; } < "$file"
            token=$(sha256sum < "$CREDENTIALS_DIRECTORY/$credential" | cut -c1-16)
            echo "greeting $message, token $token"
          '';
        }
      );
    };
  };
}

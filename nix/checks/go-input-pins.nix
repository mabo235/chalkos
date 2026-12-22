# Tests the exported check, including the messages of the expected failures.
{ pkgs, self }:
let
  rev = "1234567890abcdef1234567890abcdef12345678";
  tag = "v1.2.3";
  module = "example.org/core";
  check =
    {
      version ? tag,
      ref ? tag,
      required ? true,
      missingNode ? false,
      extra ? "",
    }:
    let
      src = pkgs.linkFarm "pin-fixture" {
        "go.mod" = pkgs.writeText "go.mod" ''
          module example.org/consumer
          go 1.24
          // require ${module} v9.9.9
          require example.org/base v0.0.1
          require (
            ${pkgs.lib.optionalString (version != null) "${module} ${version} // indirect"}
          )
          ${extra}
        '';
        "flake.lock" = pkgs.writeText "flake.lock" (
          builtins.toJSON {
            version = 7;
            root = "consumer";
            nodes = {
              consumer.inputs.base = "core";
              consumer.inputs.core = "core_2";
              core.original.ref = "v0.0.1";
              core.locked.rev = rev;
            }
            // pkgs.lib.optionalAttrs (!missingNode) {
              core_2 = {
                original = if ref == null then { inherit rev; } else { inherit ref; };
                locked = { inherit rev; };
              };
            };
          }
        );
      };
    in
    self.lib.goInputPinsCheck {
      inherit pkgs src;
      modules."example.org/base".input = "base";
      modules.${module} = {
        input = "core";
        inherit required;
      };
    };
  refused = args: reason: ''
    grep -F -- ${pkgs.lib.escapeShellArg reason} ${pkgs.testers.testBuildFailure (check args)}/testBuildFailure.log
  '';
  prerelease = "v1.2.3-rc-with-hyphens";
in
pkgs.runCommand "chalkos-go-input-pins" { } ''
  test -e ${check { }}
  test -e ${
    check {
      version = "v2.0.0+incompatible";
      ref = "v2.0.0";
    }
  }
  test -e ${
    check {
      version = "v2.0.1-0.20260102030405-1234567890ab+incompatible";
      ref = null;
    }
  }
  ${refused {
    version = "v2.0.0+incompatible";
    ref = "v2.0.1";
  } "but flake.lock pins"}
  test -e ${
    check {
      version = prerelease;
      ref = prerelease;
    }
  }
  test -e ${
    check {
      version = "v0.0.0-20260102030405-1234567890ab";
      ref = null;
    }
  }
  test -e ${check { version = "v1.2.4-0.20260102030405-1234567890ab"; }}
  test -e ${
    check {
      version = null;
      required = false;
      missingNode = true;
    }
  }
  ${refused {
    ref = "v1.2.4";
    required = false;
  } "but flake.lock pins"}
  ${refused { version = "v1.2.4-0.20260102030405-aaaaaaaaaaaa"; } "but flake.lock pins"}
  ${refused { version = null; } "missing required module"}
  ${refused { missingNode = true; } "missing a locked revision"}
  ${refused { extra = "replace ${module} => ../core"; } "go.mod replaces"}
  touch "$out"
''

# The fixture hook program as the flavor of the test images. TestUpgrade uses it to call a hook of a
# flavor that only consists of hook programs through chalkd, and one of its operations through
# chalkctl. chalkctl status shows the section of its status hooks. Every test image has it, because
# all images of a cluster must have the same flavor.
{
  chalkosLib,
  config,
  lib,
  pkgs,
  ...
}:
let
  program = lib.getExe pkgs.chalkos.chalkos-hook-fixture;
in
{
  chalkos.flavor = "chalktest";
  chalkos.hooks = {
    echo = chalkosLib.hook {
      inherit program;
      role = "reader";
    };
    settle = chalkosLib.hook { inherit program; };
    refuse = chalkosLib.hook {
      inherit program;
      role = "reader";
    };
    token = chalkosLib.hook {
      inherit program;
      role = "reader";
    };
    # Runs without the hardened sandbox, so that peek only sees chalkd's minimum for hook units.
    peek = chalkosLib.hook {
      inherit program;
      role = "reader";
      sandbox = chalkosLib.sandbox.noExec;
    };
    check-delivery = chalkosLib.hook { inherit program; };
    # Thin clients of chalktest-agent's socket. One reads its status, the other makes it connect to
    # another node's agent.
    agent-status = chalkosLib.hook {
      inherit program;
      role = "reader";
    };
    agent-dial = chalkosLib.hook {
      inherit program;
      role = "reader";
    };
    material-digest = chalkosLib.hook {
      inherit program;
      role = "reader";
      materials = [ "chalktestToken" ];
    };
    status = chalkosLib.hook {
      inherit program;
      role = "reader";
    };
    status-admin = chalkosLib.hook {
      inherit program;
      role = "admin";
    };
  };
  # Refuses a Greeting whose message is "refuse this delivery", and any delivery while
  # /run/chalktest-busy exists.
  chalkos.nodeHooks.deliveryCheck = config.chalkos.hooks.check-delivery;
  # chalkctl chalktest greet, or ct greet, runs echo on one node of the cluster and returns its
  # message as the output.
  chalkos.orchestration = {
    # The flavor's section of chalkctl status and its tab on the console.
    status = {
      hook = config.chalkos.hooks.status;
      admin = config.chalkos.hooks.status-admin;
    };
    commands.names = [
      "chalktest"
      "ct"
    ];
    operations.greet = chalkosLib.operation {
      help = "Echo a greeting on a node of the cluster";
      args.text = lib.mkOption {
        type = lib.types.str;
        default = "hello";
        description = "The greeting.";
      };
      steps = [
        (config.chalkos.hooks.echo.on (chalkosLib.on.anyOf (chalkosLib.cel "true")) {
          args.message = chalkosLib.cel "args.text";
          output = {
            name = "greeting";
            type = "text";
          };
        })
      ];
    };
  };
}

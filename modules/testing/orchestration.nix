# A descriptor for the chalktest flavor of the fixture hook program, with orchestration tests: a
# bring-up, a reboot, a disruption and a rotation of the material group fixture. Only the
# image-tests check uses it. The e2e images have neither the descriptor nor the material group.
{
  chalkosLib,
  config,
  ...
}:
let
  inherit (chalkosLib) cel on;
  inherit (config.chalkos) hooks;
in
{
  chalkos.orchestration = {
    roles.member = cel "true";
    order = [
      {
        select = cel "true";
        maxParallel = 1;
      }
    ];
    phases = {
      beforeReboot.gates = [
        (hooks.echo.on (on.anyOf (cel "node.name != target.name")) {
          args.message = cel "target.name";
        })
      ];
      afterReboot.actions = [ (hooks.settle.on on.target { completion = true; }) ];
      # When a node is removed, settle runs on another node. When a name is revoked and retired, one
      # node echoes it.
      remove.actions = [
        (hooks.settle.on (on.anyOf (cel "node.name != target.name")) { })
      ];
      revoke.actions = [
        (hooks.echo.on (on.anyOf (cel "true")) {
          when = cel "entry.retired";
          args.message = cel "entry.name";
        })
      ];
    };
    # The first node by name bootstraps the cluster. The cluster's ID is the name that echo returns
    # there. The other nodes join one at a time.
    bootstrap = {
      select = cel "true";
      actions = [ (hooks.echo.on on.target { args.message = cel "'bootstrap'"; }) ];
      clusterId = cel "string(steps.echo.facts.self)";
    };
    join = {
      order = [
        {
          select = cel "true";
          maxParallel = 1;
        }
      ];
      joined = cel "true";
    };
    # Every node goes through each phase in turn. settle runs after the node's delivery, and the
    # node is done once echo answers on it. The finish waits ten minutes after the switch, and until
    # echo answers on one node.
    rotations.fixture = {
      hooks = [ hooks.settle ];
      gate = hooks.echo.on on.target { args.message = cel "rotation.phase"; };
      finishAfter = cel "duration('10m')";
      finishGuards.echoed = hooks.echo.on (on.anyOf (cel "true")) { args.message = cel "'finish'"; } // {
        expectWithin = "10m";
      };
    };
  };

  chalkos.secrets = {
    materials = {
      fixtureCA = {
        type = "x509-ca";
        subject.commonName = "chalktest fixture";
        group = "fixture";
      };
      fixtureKey = {
        type = "random";
        group = "fixture";
      };
    };
    shares = [
      {
        to = cel "true";
        key = [
          "fixtureCA"
          "fixtureKey"
        ];
      }
    ];
  };

  # Runs the scenarios in ./orchestration: a reboot and a disruption of node-1, a rotation of the
  # material and a bring-up from nothing.
  chalkos.tests.fixture-orchestration = chalkosLib.simulation { scenarios = ./orchestration; };
}

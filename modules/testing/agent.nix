# The service of the test flavor chalktest: chalktest-agent of test/fixtures/agent. It shows how a
# flavor from another repository runs a service on an unmodified chalkd.
#
# - The agent is granted the node's certificate and serves peers with it on port 50100.
# - It is granted the withheld Manifest documents and is the only one to read their objects.
# - chalkd reloads it on a new Greeting, the boot's health check waits for it, and Status reports its
#   certificate.
# - Its output chalktest-facts has the image's flavor facts and the messages of the Greetings.
# - Every node gets the flavor's material chalktestToken, which the hook material-digest reads.
# - Only c1 gets the node issuer with its key. The other nodes renew their certificates through c1's
#   chalkd, at the Endpoint issuer.
{
  chalkosLib,
  config,
  lib,
  pkgs,
  ...
}:
let
  agent = "chalktest-agent.service";
  facts = "${config.chalkos.outputs.chalktest-facts.dir}/facts.json";
in
{
  chalkos.flavorFacts.image = lib.mkDefault "test";

  chalkos.secrets = {
    materials.chalktestToken = {
      type = "random";
      bytes = 32;
    };
    shares = [
      {
        to = chalkosLib.cel "true";
        key = [ "chalktestToken" ];
      }
      {
        to = chalkosLib.cel "node.name == 'c1'";
        key = [ "nodeIssuer" ];
      }
    ];
    grantTo.${agent} = [ "node" ];
  };
  chalkos.nodeCertificate.renewVia.endpoint = chalkosLib.cel "'issuer'";

  chalkos.kinds.Manifest = {
    group = "chalktest.example.org";
    version = "v1alpha1";
    withheld = true;
    spec.object = lib.mkOption {
      type = chalkosLib.types.embeddedObject;
      description = "An object the agent reads as it is.";
    };
  };

  chalkos.outputs.chalktest-facts = {
    inputs = [ "Greeting" ];
    render = [
      (pkgs.writeShellScript "chalktest-facts" ''
        exec ${lib.getExe pkgs.jq} -c --slurpfile image "$1" \
          '{image: $image[0].image, greetings: [.documents.Greeting // [] | .[].spec.message]}' > "$OUT/facts.json"
      '')
      config.environment.etc."chalkos/flavor-facts.json".source
    ];
  };
  chalkos.effects.chalktest-agent = chalkosLib.reloadOn { kinds = [ "Greeting" ]; } [ agent ];
  chalkos.upgrade.healthUnits = [ agent ];
  chalkos.certificates.agent.file = "/var/lib/chalktest/agent.crt";

  networking.firewall.allowedTCPPorts = [ 50100 ];
  systemd.services.chalktest-agent = {
    description = "The chalktest flavor's agent";
    wantedBy = [ "multi-user.target" ];
    # Gives the agent the Manifests as credentials.
    chalkos.kinds = [ "Manifest" ];
    # It connects to the agents of other nodes over TCP, on an unprivileged port.
    serviceConfig = chalkosLib.sandbox.hardened // {
      RestrictAddressFamilies = [
        "AF_UNIX"
        "AF_INET"
        "AF_INET6"
      ];
      Type = "notify";
      ExecStart = "${lib.getExe pkgs.chalkos.chalktest-agent} --facts ${facts}";
      ExecReload = "${pkgs.coreutils}/bin/kill -HUP $MAINPID";
      RuntimeDirectory = "chalktest";
      StateDirectory = "chalktest";
      Restart = "on-failure";
    };
  };
}

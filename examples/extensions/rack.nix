# The Rack kind records a node's rack position, and a unit on the node reads it. Add this module to
# an image to make it accept Rack documents.
#
# The rack-survey tool writes to a file where it found the node. A running node that was surveyed
# accepts only that location. An install reads no facts, so it accepts any location.
#
# The comments # --8<-- mark the sections the docs include.
{
  chalkosLib,
  config,
  lib,
  ...
}:
{
  chalkos.kinds.Rack = {
    group = "rack.example.org";
    version = "v1alpha1";
    description = "The rack and height unit a node is mounted in.";
    spec.location = chalkosLib.mkOption {
      type = lib.types.nonEmptyStr;
      example = "rack-a/u12";
      description = "Rack and height unit the node is mounted in.";
      rules = [
        {
          description = "A Rack's location is the one the rack survey found.";
          rule = "facts.rackSurvey == null || self == facts.rackSurvey.location";
          messageExpression = ''"the survey found the node at " + facts.rackSurvey.location + ", not at " + self + "; fix the location, or survey the node again"'';
        }
      ];
    };
  };
  # The result of the rack survey, {"location": "rack-a/u12"}, or null if the node has not been
  # surveyed.
  chalkos.facts.rackSurvey.file = "/var/lib/rack-survey/location.json";
  # The unit reads the Rack when it starts, so a changed Rack restarts it.
  chalkos.effects.rack-location = chalkosLib.restartOn { kinds = [ "Rack" ]; } [
    "rack-location.service"
  ];
  # --8<-- [start:unit]
  systemd.services.rack-location = {
    # Makes chalkd write the node's Rack below /run/chalkos/config for this unit.
    chalkos.kinds = [ "Rack" ];
    wantedBy = [ "multi-user.target" ];
    serviceConfig = {
      Type = "oneshot";
      RemainAfterExit = true;
      # A path that the kind does not have fails the image's evaluation.
      ExecStart = config.chalkos.kinds.Rack.get {
        name = "rack";
        path = "spec.location";
      };
    };
  };
  # --8<-- [end:unit]
}

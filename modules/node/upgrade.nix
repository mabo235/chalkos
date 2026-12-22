# What an image needs to be upgraded to and from. The image describes itself in os-release, which is
# part of the signed UKI. chalkd compares the platform of an upgrade with its own and takes the
# number of boot tries from the image it installs.
#
# An image has no version and is identified by the root hash of its store. chalkd numbers the UKIs
# it installs by generation, and systemd-boot boots the highest one first. A boot that the boot
# loader counts is only marked good after chalkd found the node healthy.
{
  chalkosLib,
  config,
  lib,
  pkgs,
  ...
}:
let
  cfg = config.chalkos.upgrade;
  inherit (pkgs.chalkos) chalkd;
in
{
  options.chalkos.upgrade = {
    bootTries = lib.mkOption {
      type = lib.types.ints.positive;
      default = 3;
      description = ''
        How often systemd-boot boots this image after an upgrade installed it before it falls
        back to the image the node ran before, unless a boot was found healthy first.
      '';
    };
    healthTimeout = lib.mkOption {
      type = lib.types.ints.positive;
      default = 300;
      description = ''
        Seconds a boot of this image that systemd-boot counts has to become healthy. Then
        chalkd reboots the node, so the boot loader tries again or falls back. A boot that is
        not healthy this long after systemd finished starting it has settled, also when it is not
        counted, and chalkctl stops waiting for it.
      '';
    };
    healthIgnoreUnits = lib.mkOption {
      type = lib.types.listOf lib.types.str;
      default = [ ];
      example = [ "example-sync.service" ];
      description = ''
        Units of the boot whose failure leaves the node healthy. Only units multi-user.target and
        sysinit.target pull in count; jobs that timers and sockets start never do. A config's trial
        ignores them too.
      '';
    };
    healthUnits = lib.mkOption {
      type = lib.types.listOf lib.types.str;
      default = [ ];
      example = [ "acmedb-agent.service" ];
      description = ''
        Units that must be active for a boot to be healthy, such as a flavor's services, by their
        full names. A unit still starting keeps the boot waiting, and the health check names the
        status text a `Type=notify` service last reported, as what it waits for. A config's trial
        checks them too.
      '';
    };
  };

  config = {
    assertions =
      map (unit: {
        assertion = config.systemd.units ? ${unit};
        message = "chalkos.upgrade.healthUnits names ${unit}, which the image defines no unit of";
      }) cfg.healthUnits
      ++ [
        {
          assertion = config.system.image.version == null;
          message = "chalkos orders boot entries by generation; pass revision and tag to mkImages for provenance";
        }
        # UKIs are named <image ID>_<generation>.efi. systemd-boot only lowercases the IDs of
        # entries without a tries counter, and reads the last "+" in a name as the start of the
        # counter. With other characters, the entries of one image could therefore get two different
        # IDs.
        {
          assertion =
            config.system.image.id != null && builtins.match "[a-z0-9._-]+" config.system.image.id != null;
          message = "system.image.id must consist of lower-case letters, digits, \".\", \"_\" and \"-\", as it names the image's boot entries";
        }
      ];
    # On boots that the boot loader counts, systemd-bless-boot.service pulls in boot-complete.target
    # and marks the boot good when the target is reached. This unit only lets that happen if the
    # node is healthy.
    #
    # A counted boot can hang before this unit starts, for example at a prompt in the initrd to
    # unlock a disk, or in chalkos-config. The node then stays in that boot until it is reset. Only
    # after the reset does the boot loader try the entry again or fall back.
    systemd.services.chalkos-health = {
      description = "Decide whether this boot is healthy";
      requiredBy = [ "boot-complete.target" ];
      before = [ "boot-complete.target" ];
      after = [ "chalkd.service" ];
      path = [ config.systemd.package ];
      serviceConfig = chalkosLib.sandbox.noExec // {
        Type = "oneshot";
        RemainAfterExit = true;
        ExecStart = "${lib.getExe chalkd} health --wait ${toString cfg.healthTimeout}${
          lib.concatMapStrings (unit: " --ignore-unit ${lib.escapeShellArg unit}") cfg.healthIgnoreUnits
        }${lib.concatMapStrings (unit: " --require-unit ${lib.escapeShellArg unit}") cfg.healthUnits}";
        TimeoutStartSec = cfg.healthTimeout + 60;
        # If the check was stopped by the timeout above or crashed, treat the boot as unhealthy.
        # Reboot only if the boot loader then moves on to another try or entry. FailureAction=reboot
        # would also reboot an entry that has no tries left and was booted because there is no
        # other. systemd-boot would boot it again, in a loop.
        ExecStopPost = "${lib.getExe chalkd} health --stopped";
      };
    };
    # chalkd only confirms the trial of a config on a node that this check would find healthy, so it
    # ignores and requires the same units. Its status reports a boot as settled once the health
    # timeout has passed after systemd finished starting. An unhealthy boot is unlikely to recover
    # after that.
    systemd.services.chalkd.environment = {
      CHALKD_HEALTH_TIMEOUT = toString cfg.healthTimeout;
    }
    // lib.optionalAttrs (cfg.healthIgnoreUnits != [ ]) {
      CHALKD_HEALTH_IGNORE_UNITS = lib.concatStringsSep " " cfg.healthIgnoreUnits;
    }
    // lib.optionalAttrs (cfg.healthUnits != [ ]) {
      CHALKD_HEALTH_REQUIRE_UNITS = lib.concatStringsSep " " cfg.healthUnits;
    };

    system.nixos.extraOSReleaseArgs = {
      # systemd-boot orders the UKIs of an image ID by IMAGE_VERSION before it compares their IDs.
      # If IMAGE_VERSION is missing, as in NixOS without a version, it uses VERSION. With an empty
      # value, the generations in the UKIs' names decide.
      IMAGE_VERSION = "";
      CHALKOS_BOOT_TRIES = toString cfg.bootTries;
    }
    // lib.optionalAttrs (config.chalkos.image.name != null) {
      CHALKOS_IMAGE = config.chalkos.image.name;
    }
    // lib.optionalAttrs (config.chalkos.platform.name != null) {
      CHALKOS_PLATFORM = config.chalkos.platform.name;
    };
  };
}

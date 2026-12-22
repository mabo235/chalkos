# Grants: a unit can read the config kinds in systemd.services.<unit>.chalkos.kinds. chalkd writes
# the node's documents of those kinds below /run/chalkos/config, and the values of their secretRef
# fields into the unit's credentials. chalkcfg is on the unit's PATH.
#
# The documents of a withheld kind only go into the unit's credentials, as
# document_<Kind>.<name>.json. A grant never restarts the unit; that needs an effect (see
# effects.nix).
{
  chalkosLib,
  config,
  lib,
  pkgs,
  ...
}:
let
  inherit (pkgs.chalkos) chalkcfg;
  checkKinds = chalkosLib.internal.checkKinds config.chalkos.kinds;
  # Whether one of the kinds in names is withheld. A granted unit gets such documents as
  # credentials.
  withheldIn = names: lib.any (k: config.chalkos.kinds.${k}.withheld or false) names;

  grant =
    { name, config, ... }:
    {
      options.chalkos.kinds = lib.mkOption {
        type = lib.types.listOf lib.types.str;
        default = [ ];
        example = [ "Peer" ];
        description = ''
          Config kinds the unit reads, by name: attributes of `chalkos.kinds`, or networkd's
          `Network`, `NetDev` and `Link`. The documents of a kind of `chalkos.kinds` are in its
          `dir`, networkd's below `/run/chalkos/config/networkd.chalkos.dev`, and `chalkcfg` is
          on the unit's `PATH`. The values their `secretRef` fields name are the unit's
          credentials `secret_<secret>.<key>`. A grant never restarts the unit: an effect of
          `chalkos.effects` does. The documents of a withheld kind are not in its `dir` but the
          unit's credentials `document_<Kind>.<name>.json`, whole.
        '';
      };
      # systemd loads every file of the directory as the credential secret_<file>. When chalkd loads
      # the node's config, it creates the directory for every granted unit, even if it stays empty.
      #
      # The directory is missing on a node without config, as in maintenance mode, and on one whose
      # chalkos-config failed. systemd would then fail the unit, so SetCredential= provides a
      # placeholder credential. A unit that needs its credentials must check for the directory
      # itself.
      config = lib.mkIf (config.chalkos.kinds != [ ]) {
        serviceConfig = {
          LoadCredential = checkKinds "systemd.services.${name}.chalkos.kinds" config.chalkos.kinds (
            [ "secret:/run/chalkos/credentials/${name}" ]
            ++ lib.optional (withheldIn config.chalkos.kinds) "document:/run/chalkos/documents/${name}"
          );
          # systemd ignores SetCredential= with an empty value.
          SetCredential = [
            "secret:none"
          ]
          ++ lib.optional (withheldIn config.chalkos.kinds) "document:none";
        };
        path = [ chalkcfg ];
      };
    };

  granted = lib.filterAttrs (_: s: s.chalkos.kinds != [ ]) config.systemd.services;

  # A grant for a service that does not exist, for example because of a typo, creates an empty unit.
  # The build therefore checks that each granted unit has ExecStart= in its unit file or a drop-in.
  # This includes units from packages.
  #
  # grep reads the files directly, because grep -q in a pipe can kill the writer with SIGPIPE, which
  # fails the pipe under pipefail. -s suppresses the error for a unit without drop-ins; a match
  # still succeeds.
  grantsCheck = pkgs.runCommand "chalkos-grants-check" { } ''
    units=${config.environment.etc."systemd/system".source}
    for name in ${lib.escapeShellArgs (lib.attrNames granted)}; do
      if ! grep -qs '^ExecStart=' "$units/$name.service" "$units/$name.service.d"/*.conf; then
        echo "systemd.services.$name.chalkos.kinds grants kinds to $name.service, which runs nothing: neither its unit file nor a drop-in has ExecStart=" >&2
        exit 1
      fi
    done
    touch $out
  '';

  # What chalkd needs to know about each granted unit.
  servicesJSON = builtins.toJSON (
    lib.mapAttrs (name: s: {
      kinds = checkKinds "systemd.services.${name}.chalkos.kinds" s.chalkos.kinds s.chalkos.kinds;
    }) granted
  );
in
{
  options.systemd.services = lib.mkOption {
    type = lib.types.attrsOf (lib.types.submodule grant);
  };

  config = {
    chalkos.imageDirectory.checks = [ grantsCheck ];
    system.build.chalkosServices = pkgs.writeText "chalkos-services.json" servicesJSON;
    environment.etc."chalkos/services.json".text = servicesJSON;
  };
}

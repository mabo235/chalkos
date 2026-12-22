# The config kinds Network, NetDev and Link of networkd, and the output that renders their documents
# as networkd units. The schemas are generated from the tables of the image's systemd, so they
# accept exactly the sections and keys its networkd reads.
#
# These kinds have no get function. Their schemas only exist once systemd's tables are built, and a
# section may be an object or a list, so a path cannot be checked during evaluation.
{
  chalkosLib,
  config,
  lib,
  pkgs,
  ...
}:
let
  inherit (chalkosLib.internal) schema api;

  # The description of each kind, which goes into its schema.
  descriptions = {
    Link = "A systemd .link file, which udev applies to the network devices it matches, such as to name them or set their offloads.";
    NetDev = "A systemd-networkd .netdev file, which creates a virtual network device, such as a VLAN, a bond or a bridge.";
    Network = "A systemd-networkd .network file, which configures the network devices it matches: their addresses, routes, DHCP and the virtual devices on them.";
  };
  networkdKind = kind: {
    inherit kind;
    group = api.groups.networkd;
    inherit (api) version;
    multiple = true;
    description = descriptions.${kind};
  };
  schemas = pkgs.stdenvNoCC.mkDerivation {
    name = "chalkos-networkd-schemas";
    inherit (config.systemd.package) src;
    nativeBuildInputs = [
      pkgs.chalkos.chalkos-networkd-schema
      pkgs.jq
    ];
    dontConfigure = true;
    buildPhase = ''
      runHook preBuild
      chalkos-networkd-schema \
        src/network/networkd-network-gperf.gperf \
        src/network/netdev/netdev-gperf.gperf \
        src/udev/net/link-config-gperf.gperf \
        specs
      mkdir $out
      ${lib.concatMapStrings (
        kind:
        let
          k = networkdKind kind;
          envelope = pkgs.writeText "${kind}-envelope.json" (
            builtins.toJSON (schema.envelope (k // { spec = { }; }))
          );
        in
        ''
          jq --slurpfile s specs/${lib.toLower kind}.json \
            '.properties.spec = $s[0].spec | ."$defs" = $s[0]."$defs"' \
            ${envelope} > $out/${schema.fileName k}
        ''
      ) api.networkdKinds}
      runHook postBuild
    '';
    dontInstall = true;
    dontFixup = true;
  };
in
{
  # The schemas and the kinds, which kinds/default.nix adds to those of chalkos.kinds.
  system.build.chalkosNetworkdSchemas = schemas;
  system.build.chalkosNetworkdKinds = map networkdKind api.networkdKinds;

  # Renders the node's networkd documents as units in /run/systemd/network, where they take
  # precedence over the image's own units. Only chalkos-config writes there, before networkd starts.
  # The renderer reads networkd's name of each key from the image's schemas.
  #
  # networkd has no offline validator, so the output has no check. The schemas only accept sections
  # and keys that the image's networkd reads, and the tests render examples/networkd. A flavor may
  # set its own renderer, which also writes the units of other kinds.
  chalkos.outputs.networkd = {
    inputs = api.networkdKinds;
    render = lib.mkDefault "${lib.getExe pkgs.chalkos.chalkos-render} networkd ${schemas}";
    dir = "/run/systemd/network";
    replace = true;
  };
  chalkos.tests = chalkosLib.exampleTests "networkd" ../examples/networkd;
  # systemctl reload does the same as networkctl reload. It only reads the .netdev and .network
  # units.
  chalkos.effects.networkd = {
    outputs = [ "networkd" ];
    reload = [ "systemd-networkd.service" ];
  };

  # udev applies a .link unit only while it handles a device's add event. At boot,
  # systemd-udev-trigger replays those events before chalkos-config has rendered the Link documents.
  # This unit replays them again, before networkd starts, and only on a node with Link documents.
  #
  # It only replays the events of devices with a bus parent, the physical ports. Each add event also
  # makes systemd-sysctl apply the device's sysctl.d settings again, which would undo what networkd
  # and a CNI set on virtual devices. networkd creates the virtual devices after this unit, and udev
  # applies their Link documents at that point.
  systemd.services.chalkos-links = {
    description = "Apply the node's Link documents to its network devices";
    wantedBy = [ "sysinit.target" ];
    after = [
      "chalkos-config.service"
      "systemd-udevd.service"
      "systemd-udev-trigger.service"
    ];
    before = [
      "sysinit.target"
      "network-pre.target"
      "systemd-networkd.service"
    ];
    unitConfig = {
      DefaultDependencies = false;
      ConditionPathExistsGlob = "/run/systemd/network/*.link";
    };
    serviceConfig = chalkosLib.sandbox.noExec // {
      Type = "oneshot";
      RemainAfterExit = true;
      # udev settles within seconds. If the unit hangs, let it fail instead of blocking the boot.
      TimeoutStartSec = "30s";
      # udevadm is on the unit's default PATH, which has systemd's tools.
      ExecStart = "${lib.getExe pkgs.chalkos.chalkd} apply-links";
    };
  };
  # A delivery that changes the Link documents runs the unit again, after networkd's reload. A new
  # name takes effect at once, because udev renames a device again on an add event and the kernel
  # can rename a device that is up. When udev has handled the event, networkd matches the device to
  # the units for its new name.
  #
  # start also covers a node that gets its first Link document with this delivery, where the unit
  # did not run at boot.
  chalkos.effects.links = {
    kinds = [ "Link" ];
    after = [ "networkd" ];
    restart = [ "chalkos-links.service" ];
    start = true;
  };
}

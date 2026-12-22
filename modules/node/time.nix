# The node's clock, kept by chrony. Certificates are checked against it, and until it is right,
# chalkd and the control plane may refuse valid ones. chrony therefore steps a wrong clock at boot,
# because slewing could take hours.
#
# The servers come from the node's config, since nodes with the same image may use different ones.
# The built-in output chrony renders them into a sources file. The config also sets whether to use
# the servers that DHCP announces.
{
  chalkosLib,
  config,
  lib,
  pkgs,
  ...
}:
let
  # The directory of the sources file with the TimeSync's servers, which chrony reads.
  sources = config.chalkos.outputs.chrony.dir;
  dhcpSources = "/run/chalkos/chrony-dhcp";
  inherit (config.services.chrony) package;
  inherit (chalkosLib) cel;
  inherit (chalkosLib.sandbox) noExec;
  inherit (chalkosLib.internal.api) apiVersions;
  # A server as a line of chrony's sources file.
  server =
    s:
    "server ${s.host} iburst${lib.optionalString (s.nts or true) " nts"}${
      lib.optionalString ((s.port or null) != null && s.port != 0) " port ${toString s.port}"
    }\n";
  # The TimeSync's servers, or the kind's default servers if there is no TimeSync document. Port 0
  # means NTP's default port, like null in the kind.
  template = pkgs.writeText "servers.sources.tmpl" ''
    {{- with .documents.TimeSync }}{{ range (index . 0).spec.servers -}}
    server {{ .host }} iburst{{ if .nts }} nts{{ end }}{{ with .port }}{{ if ne (print .) "0" }} port {{ . }}{{ end }}{{ end }}
    {{ end }}{{ else }}${lib.concatMapStrings server config.chalkos.kinds.TimeSync.spec.servers.default}{{ end -}}
  '';
  chalkd = lib.getExe pkgs.chalkos.chalkd;
in
{
  services.chrony = {
    enable = true;
    # Every server is in a sources file, which also sets NTS per server.
    servers = [ ];
    enableNTS = false;
    # Step the clock if it is off by more than a second, but only during the first three updates.
    makestep = {
      threshold = 1;
      limit = 3;
    };
    extraConfig = ''
      sourcedir ${sources}
      sourcedir ${dhcpSources}
      # A clock that is far off at boot would fail the check of the NTS servers' certificates. Skip
      # their time check until the clock has been set once.
      nocerttimecheck 1
      # Keep the NTS cookies on VAR, so that they survive a reboot. Otherwise the node would need a
      # new key exchange with each server, which could fail while the clock is far off.
      ntsdumpdir ${config.services.chrony.directory}
    '';
  };

  systemd.tmpfiles.rules = [ "d ${dhcpSources} 0755 root root - -" ];

  # Passes the servers that DHCP announced to chrony, if the node's TimeSync allows it. The servers
  # come from networkd's state of each link. The service runs once networkd runs at boot, when that
  # state changes, and when the TimeSync changes.
  #
  # It stays active after it ran, so that chalkd's try-restart runs it again after a change of the
  # TimeSync. A path unit does not start an active service again, so a change of the links' state
  # goes through a second service that restarts it.
  chalkos.effects.chrony-dhcp = {
    when = cel.specsChanged apiVersions.time "TimeSync";
    restart = [ "chalkos-chrony-dhcp.service" ];
  };
  # A CNI brings up several links at once at boot. Each one changes /run/systemd/netif/links and
  # restarts chalkos-chrony-dhcp. With systemd's default limits, such a burst fails the path unit
  # and both services, and a failed path unit reports no later changes. Turn off the limits: the
  # units are cheap and do the same each time.
  systemd.paths.chalkos-chrony-dhcp = {
    wantedBy = [ "multi-user.target" ];
    after = [ "chalkos-config.service" ];
    pathConfig = {
      PathChanged = "/run/systemd/netif/links";
      Unit = "chalkos-chrony-dhcp-links.service";
      TriggerLimitIntervalSec = 0;
    };
  };
  systemd.services.chalkos-chrony-dhcp-links = {
    description = "Pass the time servers DHCP announced to chrony after a link changed";
    startLimitIntervalSec = 0;
    serviceConfig = chalkosLib.sandbox.rootNoCaps // {
      Type = "oneshot";
      ExecStart = "${config.systemd.package}/bin/systemctl restart chalkos-chrony-dhcp.service";
    };
  };
  systemd.services.chalkos-chrony-dhcp = {
    description = "Pass the time servers DHCP announced to chrony";
    startLimitIntervalSec = 0;
    chalkos.kinds = [ "TimeSync" ];
    wantedBy = [ "multi-user.target" ];
    after = [
      "chalkos-config.service"
      "chronyd.service"
      "systemd-networkd.service"
    ];
    # If the TimeSync sets dhcp, chalkd writes the servers from the NTP= lines of networkd's link
    # state. It writes none without a TimeSync, or if it cannot read it, in which case it logs the
    # error. Then it runs chronyc reload sources and ignores a failure, because chronyd reads the
    # file anyway when it starts.
    path = [ package ];
    serviceConfig = noExec // {
      Type = "oneshot";
      RemainAfterExit = true;
      ExecStart = "${chalkd} chrony-dhcp ${dhcpSources}/dhcp.sources";
    };
  };
  # nixpkgs's chronyd only runs its own program.
  systemd.services.chronyd.serviceConfig = noExec;

  # The sources file has the TimeSync's servers, or chalkos's own without a TimeSync.
  #
  # chronyd only reads sourcedir files when it starts or reloads its sources, and chronyd -p only
  # parses included files, so the check includes the file. A sourcedir file may only have server,
  # pool and peer directives. The template checks nothing itself, so the check also refuses any
  # other line. The tests run the check on examples/chrony and on none.yaml of examples/networkd.
  chalkos.outputs.chrony = {
    inputs = [ "TimeSync" ];
    render = chalkosLib.render.template template;
    check = "${lib.getExe pkgs.chalkos.chalkos-render} check chrony ${package}/bin/chronyd";
  };
  chalkos.tests = chalkosLib.exampleTests "chrony" ./examples/chrony;
  # Makes a running chronyd read the sources again when they change. chalkos-chrony-dhcp handles the
  # servers from DHCP.
  chalkos.effects.chrony = {
    outputs = [ "chrony" ];
    run = "chalkd chrony-reload-sources";
  };

  # chalkd needs chrony's tools to read the tracking state for the node's status. It also runs the
  # effect chrony above from its PATH, which only reloads the sources of a running chronyd. A
  # stopped one reads them when it starts.
  systemd.services.chalkd.path = [
    package
    pkgs.chalkos.chalkd
  ];
}

# The network settings of every image: forwarding, which a flavor may turn on, and the target that
# is reached when the node's addresses have settled.
{ config, lib, ... }:
{
  options.chalkos.forwarding.enable = lib.mkOption {
    type = lib.types.bool;
    default = false;
    description = ''
      Whether the node forwards IPv4 and IPv6 packets between its interfaces, as a node that runs
      containers or routes between networks does. A flavor that needs it turns it on.
    '';
  };

  config = {
    boot.kernel.sysctl = lib.mkIf config.chalkos.forwarding.enable {
      "net.ipv4.ip_forward" = 1;
      "net.ipv6.conf.all.forwarding" = 1;
    };

    # Derive the DHCP client identifier from the port's MAC address. networkd's default is the
    # machine ID, which changes at every boot of a node. A DHCP server would then give the node a
    # new lease each time and never find its reservation.
    systemd.network.config = {
      dhcpV4Config.DUIDType = "link-layer";
      dhcpV6Config.DUIDType = "link-layer";
    };

    # Reached when the node's addresses have settled. A unit that configures or announces addresses,
    # such as a routing daemon, is ordered before the target and wanted by it. A unit that selects
    # the node's addresses is ordered after it.
    systemd.targets.chalkos-node-addresses = {
      description = "The node's addresses have settled";
      wants = [ "network-online.target" ];
      after = [ "network-online.target" ];
    };
  };
}

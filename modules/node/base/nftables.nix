# NixOS's nftables service without its shell scripts.
#
# With flushRuleset off, as in appliance.nix, the service saves commands that delete its loaded
# tables in /run/nftables/deletions.nft. A reload uses them to delete the previous ruleset's tables,
# and a stop to delete the current ones. NixOS writes and removes that file with three one-line bash
# scripts. This unit runs touch, cp and rm directly, in the same order. It keeps nixpkgs's ruleset
# file, which has nft as its interpreter, and its check.
{
  chalkosLib,
  config,
  lib,
  options,
  pkgs,
  ...
}:
let
  cfg = config.networking.nftables;
  # nixpkgs's definition of the unit, with ExecReload as the list ensure-deletions, ruleset,
  # save-deletions. This module's own definition uses mkForce, so it is not a plain list and is not
  # found here.
  upstream =
    lib.findFirst (d: lib.isList (d.nftables.serviceConfig.ExecReload or null))
      (throw "modules/node/base/nftables.nix: nixpkgs's nftables unit has no ExecReload list")
      options.systemd.services.definitions;
  rules = lib.elemAt upstream.nftables.serviceConfig.ExecReload 1;
  # The deletions of the ruleset's tables. This must be the same file that nixpkgs's ruleset
  # includes; the assertion below fails the build if it differs.
  deletions = pkgs.writeScript "nftables-deletions" ''
    ${
      if cfg.flushRuleset then
        "flush ruleset"
      else
        lib.concatStringsSep "\n" (
          lib.mapAttrsToList (_: table: ''
            table ${table.family} ${table.name}
            delete table ${table.family} ${table.name}
          '') (lib.filterAttrs (_: table: table.enable) cfg.tables)
        )
    }
    ${cfg.extraDeletions}
  '';
  saved = "/run/nftables/deletions.nft";
  coreutils = "${pkgs.coreutils}/bin";
  ensure = "${coreutils}/touch ${saved}";
  save = "${coreutils}/cp ${deletions} ${saved}";
in
{
  config = lib.mkIf cfg.enable {
    assertions = [
      {
        # Compare the paths as plain text, because a regular expression may not contain a store
        # path.
        assertion = lib.hasInfix (builtins.unsafeDiscardStringContext ''include "${deletions}"'') (
          builtins.unsafeDiscardStringContext rules.text
        );
        message = "modules/node/base/nftables.nix: nixpkgs's nftables ruleset includes deletions other than the module's; update the module to nixpkgs's nftables.nix";
      }
    ];
    # nft loads the tables through netlink, which needs CAP_NET_ADMIN. The unit writes the deletions
    # to its runtime directory /run/nftables.
    systemd.services.nftables.serviceConfig = chalkosLib.sandbox.hardened // {
      CapabilityBoundingSet = [ "CAP_NET_ADMIN" ];
      RestrictAddressFamilies = [
        "AF_UNIX"
        "AF_NETLINK"
      ];
      ExecStart = lib.mkForce [
        ensure
        rules
      ];
      ExecStartPost = lib.mkForce save;
      ExecReload = lib.mkForce [
        ensure
        rules
        save
      ];
      ExecStop = lib.mkForce [
        "${pkgs.nftables}/bin/nft -f ${saved}"
        "${coreutils}/rm ${saved}"
      ];
    };
  };
}

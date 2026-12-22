# Access to config at runtime, and what a delivery does to services. Each part has its own file in
# this directory. chalkcfg prints the documents and is on the system path of every image.
{
  config,
  lib,
  pkgs,
  ...
}:
{
  imports = [
    ./grants.nix
    ./outputs.nix
    ./validators.nix
    ./effects.nix
    ./tests.nix
  ];

  # The installer is not a node image and never has config to query.
  environment.systemPackages = lib.mkIf (config.chalkos.image.name != null) [
    pkgs.chalkos.chalkcfg
  ];
}

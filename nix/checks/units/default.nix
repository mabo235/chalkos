# Checks that run the scripts of the test image's units as on a node, each in its own namespaces.
# The check <name> is in <name>.nix.
{ pkgs, checkLib, ... }:
let
  inherit (pkgs) lib;
  inherit (checkLib) worker unitCheck;
  arguments = {
    inherit
      pkgs
      lib
      checkLib
      worker
      unitCheck
      ;
  };
in
lib.mapAttrs' (
  file: _: lib.nameValuePair (lib.removeSuffix ".nix" file) (import (./. + "/${file}") arguments)
) (removeAttrs (builtins.readDir ./.) [ "default.nix" ])

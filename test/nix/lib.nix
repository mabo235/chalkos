# Helpers of the evaluation tests.
{
  lib,
  flakeLib,
}:
rec {
  # Whether the full evaluation of the value fails.
  fails = value: !(builtins.tryEval (builtins.deepSeq value true)).success;
  # Whether the image c fails an assertion whose message contains part.
  refuses = part: c: lib.any (a: !a.assertion && lib.hasInfix part a.message) c.assertions;
  # The parsed /etc/chalkos/<file> of the image c.
  etcJSON =
    file: c:
    builtins.fromJSON (builtins.unsafeDiscardStringContext c.environment.etc."chalkos/${file}".text);
  # Whether the list has a package of the given name.
  hasPackage = name: lib.any (p: lib.getName p == name);
  # The metal image worker-metal without a flavor and with the given NixOS modules.
  worker =
    modules:
    (flakeLib.mkImage {
      name = "worker-metal";
      platform = "metal";
      inherit modules;
    }).nixos.config;
  # The installer with the given NixOS modules.
  installer = modules: (flakeLib.mkInstaller { inherit modules; }).nixos.config;
}

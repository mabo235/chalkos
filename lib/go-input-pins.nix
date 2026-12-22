# Check direct flake inputs against the corresponding go.mod requirements.
# The build reads only the two manifests and never resolves or downloads modules.
{
  pkgs,
  src,
  modules,
  go ? pkgs.chalkos.go,
}:
let
  mapping = pkgs.lib.mapAttrs (
    module:
    {
      input,
      required ? true,
    }:
    assert pkgs.lib.assertMsg (
      module != "" && builtins.isString input && input != "" && builtins.isBool required
    ) "goInputPinsCheck: invalid mapping for ${module}";
    {
      inherit input required;
    }
  ) modules;
in
assert pkgs.lib.assertMsg (modules != { }) "goInputPinsCheck: supply at least one module";
pkgs.runCommand "go-input-pins"
  {
    inherit src;
    nativeBuildInputs = [
      go
      pkgs.jq
    ];
    GOTOOLCHAIN = "local";
    GOPROXY = "off";
    GOWORK = "off";
    pins = builtins.toJSON mapping;
  }
  ''
    go mod edit -json "$src/go.mod" > module.json
    jq -e --argjson pins "$pins" --slurpfile lock "$src/flake.lock" \
      -f ${./go-input-pins.jq} module.json > /dev/null
    touch "$out"
  ''

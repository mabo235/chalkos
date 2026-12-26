# The Hardware kind records the vendor and model of a node's server, and a unit logs them. The unit
# gets the documents as an output: an environment file rendered from a template. A test renders the
# file from the example in hardware-examples. Add this module to an image to make it accept Hardware
# documents.
#
# The comments # --8<-- mark the sections the docs include.
# --8<-- [start:head]
{
  chalkosLib,
  config,
  lib,
  pkgs,
  ...
}:
{
  # --8<-- [start:kind]
  chalkos.kinds.Hardware = {
    group = "hardware.example.org";
    version = "v1alpha1";
    description = "Who made the node's server and which model it is.";
    spec = {
      vendor = lib.mkOption {
        type = lib.types.nonEmptyStr;
        example = "Supermicro";
        description = "Vendor of the node's server.";
      };
      model = lib.mkOption {
        type = lib.types.nonEmptyStr;
        example = "SYS-E300-9D";
        description = "Model of the node's server.";
      };
      assetTag = lib.mkOption {
        type = lib.types.nullOr lib.types.nonEmptyStr;
        default = null;
        example = "HL-0042";
        description = "Asset tag of the server, if it has one.";
      };
    };
  };
  # --8<-- [end:kind]
  # --8<-- [start:output]
  # hardware.env has VENDOR, MODEL and ASSET_TAG. It is empty on a node without a Hardware document.
  chalkos.outputs.hardware = {
    inputs = [ "Hardware" ];
    render = chalkosLib.render.template ./hardware.env.tmpl;
  };
  # --8<-- [end:output]
  # --8<-- [end:head]
  # --8<-- [start:test]
  # The image must accept the example and render it to the hardware.env of the golden file.
  chalkos.tests.hardware-server = {
    config = ./hardware-examples/server.yaml;
    outputs.hardware = ./tests/server/hardware;
  };
  # --8<-- [end:test]
  # --8<-- [start:tail]
  # The unit reads the file when it starts, so a changed file restarts it.
  chalkos.effects.hardware-info = chalkosLib.restartOn { outputs = [ "hardware" ]; } [
    "hardware-info.service"
  ];
  systemd.services.hardware-info = {
    wantedBy = [ "multi-user.target" ];
    serviceConfig = {
      Type = "oneshot";
      # Keeps the unit active after it ran, so that chalkd's try-restart runs it again.
      RemainAfterExit = true;
      # Defaults, which the file's variables replace on a node with a Hardware document.
      Environment = [
        "VENDOR=unknown"
        "MODEL=unknown"
      ];
      EnvironmentFile = "-${config.chalkos.outputs.hardware.dir}/hardware.env";
      # systemd expands the variables itself: ${NAME} becomes one argument, and $NAME disappears
      # when empty.
      ExecStart = "${pkgs.coreutils}/bin/echo hardware: \${VENDOR} \${MODEL} $ASSET_TAG";
    };
  };
}
# --8<-- [end:tail]

# chalkos-render renders chalkosLib.render.template and .documents and the built-in output networkd.
# It also checks the files of outputs and runs the validators of chalkosLib.validate.jq. It is part
# of every image, so it is stripped and only uses the standard library and these packages.
{ buildGoProgram }:
buildGoProgram {
  pname = "chalkos-render";
  paths = [
    ../../cmd/chalkos-render
    ../../pkg/jsonfile
    # The built-in output networkd, and helpers for renderers in Go.
    ../../pkg/outputs/networkd
    ../../pkg/outputs/render
    # Writes the schemas of the networkd kinds. The renderer needs its names.
    ../../pkg/networkdschema
    # Values shared by Nix and Go, used by the refusals.
    ../../pkg/constants
    # The format of the refusals that chalkd reads.
    ../../pkg/refusals
  ];
  ldflags = [
    "-s"
    "-w"
  ];
}

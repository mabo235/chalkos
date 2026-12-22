# Generates the spec schemas of the networkd kinds from systemd's gperf tables when an image is
# built.
{ buildGoProgram }:
buildGoProgram {
  pname = "chalkos-networkd-schema";
  paths = [
    ../../cmd/chalkos-networkd-schema
    ../../pkg/networkdschema
  ];
}

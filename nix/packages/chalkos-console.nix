# chalkos-console, the console on a machine's screen. It is part of every image with
# chalkos.console.enable, so it is statically linked and stripped, and its source only has the
# packages it imports.
{ buildGoProgram }:
buildGoProgram {
  pname = "chalkos-console";
  paths = [
    ../../cmd/chalkos-console
    ../../pkg/api
    ../../pkg/askpassword
    ../../pkg/client
    ../../pkg/console
    ../../pkg/constants
    ../../pkg/hook
    ../../pkg/strs
    ../../pkg/jsonfile
    ../../pkg/pki
    ../../pkg/reason
    ../../pkg/statusview
  ];
  ldflags = [
    "-s"
    "-w"
  ];
}

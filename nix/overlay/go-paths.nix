# The source paths, in addition to go.mod and go.sum, for everything built from the whole tree:
# chalkctl, chalklab, the e2e tests, the container test, and the go-unit and go-lint checks.
{ lib }:
[
  ../../cmd
  ../../pkg
  ../../test/bootmedia
  ../../test/container
  ../../test/e2e
  ../../test/fixtures
  # chalkd's tests compare the RPC comments in the proto files with the permissions tables.
  (lib.fileset.fileFilter (f: f.hasExt "proto") ../../api/chalkos)
]

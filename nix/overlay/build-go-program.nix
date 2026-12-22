# Builds the Go programs of this repository.
#
# - They share go.mod and go.sum. With proxyVendor the module download depends only on those two
#   files, so one vendorHash works for programs built from different parts of the source.
# - A program is built from cmd/<pname> unless subPackages is set.
# - Tests are not run here, but by the go-unit check. The source leaves out _test.go files and
#   testdata directories unless the program runs or builds tests, so a change to a test does not
#   rebuild programs and images.
# - The Go toolchain is go of the chalkos scope; see default.nix.
# - The linker sets the version from version.nix in pkg/version. For chalkctl and chalkbuild, the
#   flake's packages also set the git revision there.
# - meta has chalkos's licence, Apache-2.0.
{
  buildGoModule,
  cacert,
  gitMinimal,
  go,
  lib,
}:
{
  pname,
  # Source paths in addition to go.mod and go.sum.
  paths,
  # Keeps the tests in the source, for a program that runs or builds them.
  withTests ? false,
  # Linker flags in addition to the one that sets the version.
  ldflags ? [ ],
  ...
}@args:
let
  version = import ../../version.nix;
  # The testdata directories below a source path.
  testdata =
    dir:
    lib.concatLists (
      lib.mapAttrsToList (
        name: type:
        if type != "directory" then
          [ ]
        else if name == "testdata" then
          [ (dir + "/${name}") ]
        else
          testdata (dir + "/${name}")
      ) (builtins.readDir dir)
    );
  tests = lib.fileset.unions (
    [ (lib.fileset.fileFilter (f: lib.hasSuffix "_test.go" f.name) ../../.) ]
    ++ lib.concatMap testdata (lib.filter (p: lib.isPath p && lib.pathIsDirectory p) paths)
  );
  sources = lib.fileset.unions (
    [
      ../../go.mod
      ../../go.sum
    ]
    ++ paths
  );
in
(buildGoModule.override { inherit go; }) (
  {
    inherit version;
    ldflags = [ "-X github.com/chalkos-dev/chalkos/pkg/version.Version=${version}" ] ++ ldflags;
    src = lib.fileset.toSource {
      root = ../../.;
      fileset = if withTests then sources else lib.fileset.difference sources tests;
    };
    proxyVendor = true;
    # Run `nix run .#update-vendor-hash` to update this after a change of go.mod or go.sum.
    vendorHash = "sha256-RxjWkZjJwjmfp1J+ubsS/F+Ed/C7U7x/2rUcxQalmDE=";
    # All programs share one module download. The same name, source and inputs give the same
    # derivation, which is fetched only once.
    overrideModAttrs = _: _: {
      name = "chalkos-go-modules";
      src = lib.fileset.toSource {
        root = ../../.;
        fileset = lib.fileset.unions [
          ../../go.mod
          ../../go.sum
        ];
      };
      nativeBuildInputs = [
        go
        gitMinimal
        cacert
      ];
      preBuild = "";
      env = { };
    };
    env.CGO_ENABLED = "0";
    subPackages = [ "cmd/${pname}" ];
    doCheck = false;
    meta = {
      mainProgram = pname;
      license = lib.licenses.asl20;
    };
    # The source paths relative to the repository. The go-lint check compares them with the packages
    # the program imports.
    passthru = {
      goPaths = map (p: lib.path.removePrefix ../../. p) (lib.filter lib.isPath paths);
    }
    // args.passthru or { };
  }
  // removeAttrs args [
    "ldflags"
    "passthru"
    "paths"
    "withTests"
  ]
)

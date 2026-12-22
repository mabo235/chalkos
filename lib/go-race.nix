# goRaceCheck runs Go tests with the race detector as a check: go test -race in the build of a Go
# package, with cgo on because the detector needs it. chalkos and its flavors use it for their
# go-race checks.
let
  runTests = import ./run-tests.nix;
in
{
  # A check that runs the tests of packages, given as go test's package patterns, with -race and -v.
  #
  # goPackage is a buildGoModule package whose source has these packages. The check uses its Go
  # toolchain and module download. It fails when a test fails, reports a data race or is skipped,
  # and when no test passes. tools are added to the build's inputs and vars to its environment.
  # timeout is go test's, for all packages together.
  goRaceCheck =
    {
      goPackage,
      name ? "${goPackage.pname}-go-race",
      packages ? [ "./..." ],
      tools ? [ ],
      vars ? { },
      timeout ? "30m",
    }:
    goPackage.overrideAttrs (
      old:
      {
        pname = name;
        nativeBuildInputs = old.nativeBuildInputs or [ ] ++ tools;
        env = old.env or { } // {
          CGO_ENABLED = "1";
        };
        buildPhase = ''
          runHook preBuild
          ${runTests "go test -race -v -timeout ${timeout} ${toString packages}"}
          runHook postBuild
        '';
        installPhase = "touch $out";
        doCheck = false;
      }
      // vars
    );
}

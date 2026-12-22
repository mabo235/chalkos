# The flake's checks, one file per topic. If two files define the same check, the evaluation fails.
# tiers.nix assigns the checks to the tiers of CI, and ci-tiers verifies them.
{
  pkgs,
  self,
  testing,
  fixtures,
  docs,
  sbom,
}:
let
  inherit (pkgs) lib;
  arguments = {
    inherit
      pkgs
      self
      docs
      testing
      fixtures
      sbom
      ;
    checkLib = import ./lib.nix {
      inherit
        pkgs
        self
        testing
        ;
    };
  };
  checks =
    lib.foldl'
      (
        found: file:
        let
          more = import file arguments;
          both = lib.intersectLists (lib.attrNames found) (lib.attrNames more);
        in
        assert lib.assertMsg (both == [ ]) "${toString file} defines checks again: ${toString both}";
        found // more
      )
      { }
      [
        ./e2e.nix
        ./units
        ./image.nix
        ./hardening.nix
        ./eval.nix
        ./repo.nix
        ./release.nix
      ];
  names = lib.attrNames checks ++ [ "ci-tiers" ];
  tiers = import ./tiers.nix { inherit lib names; };
  # The shared test helpers as pkg/<path>: the packages in pkg/ whose names end in test, golden or
  # testwait.
  helpers =
    let
      walk =
        dir: path:
        lib.concatLists (
          lib.mapAttrsToList (
            name: type:
            lib.optionals (type == "directory") (
              lib.optional (lib.hasSuffix "test" name) "${path}/${name}"
              ++ walk (dir + "/${name}") "${path}/${name}"
            )
          ) (builtins.readDir dir)
        );
    in
    walk ../../pkg "pkg"
    ++ [
      "pkg/golden"
      "pkg/testwait"
    ];
  e2eFiles = lib.filter (lib.hasSuffix "_test.go") (lib.attrNames (builtins.readDir ../../test/e2e));
in
checks
// {
  # Verifies that:
  #
  # - every check is in exactly one tier,
  # - .github/labels.yml has the labels e2e and ci-failure and those in the tiers' e2eLabels,
  # - no label description is longer than GitHub's limit of 100 characters,
  # - testing.md or ci.md names each check in code font. The release-image-<name> checks are exempt,
  #   because ci.md names them by that pattern,
  # - testing.md has each end-to-end test file and each test helper package in the first column of a
  #   table row.
  ci-tiers =
    pkgs.runCommand "chalkos-ci-tiers"
      {
        nativeBuildInputs = [ pkgs.yq-go ];
        labels = ../../.github/labels.yml;
        expected = lib.concatLines (lib.sort lib.lessThan ([ "e2e" ] ++ lib.attrNames tiers.e2eLabels));
        testing = ../../docs/contribute/testing.md;
        ci = ../../docs/contribute/ci.md;
        checks = lib.filter (name: !lib.hasPrefix "release-image-" name) names;
        pages = e2eFiles ++ helpers;
      }
      ''
        actual=$(yq -r '.[].name | select(test("^e2e(:|$)"))' "$labels" | LC_ALL=C sort)
        if [ "$actual" != "$(printf %s "$expected" | LC_ALL=C sort)" ]; then
          echo "error: .github/labels.yml has these e2e labels:" >&2
          echo "$actual" >&2
          echo "and not those of the e2e tier:" >&2
          printf %s "$expected" >&2
          exit 1
        fi
        if ! yq -e '.[] | select(.name == "ci-failure")' "$labels" >/dev/null; then
          echo "error: .github/labels.yml has no label ci-failure, which CI's failure issues carry" >&2
          exit 1
        fi
        long=$(yq -r '.[] | select((.description | length) > 100) | .name' "$labels")
        if [ -n "$long" ]; then
          echo "error: .github/labels.yml has descriptions over GitHub's 100 characters in these labels:" >&2
          echo "$long" >&2
          exit 1
        fi
        status=0
        for name in $checks; do
          grep -qF -- "\`$name\`" "$testing" "$ci" || {
            echo "error: docs/contribute/testing.md and ci.md name no check $name" >&2
            status=1
          }
        done
        for name in $pages; do
          awk -F'|' -v name="\`$name\`" '$1 == "" && index($2, name) { found = 1 } END { exit !found }' "$testing" || {
            echo "error: docs/contribute/testing.md has no table row of $name" >&2
            status=1
          }
        done
        [ "$status" = 0 ]
        touch $out
      '';
}

# The tiers in which CI runs the flake's checks. Every check is in exactly one tier, and every name
# in a tier is a check.
#
# - Fast checks build no image. They run in one job, on every ready pull request and push to main.
# - Image checks build the images that other checks share, fetch the test registry's images or boot a
#   NixOS test VM. They run at the same times, with one job each.
# - End-to-end checks boot the test images or build their own images. They run nightly, and on a ready
#   pull request with the right label, with one job each. go-race is in this tier too, because the
#   race detector is too slow for every pull request.
#
# e2eLabels maps each label to the end-to-end checks it selects:
#
# - e2e:<name> selects e2e-<name>.
# - e2e:examples selects the examples' checks.
# - e2e:release selects the checks that build the release images, one job each.
# - e2e:race selects go-race.
# - e2e:container selects no check. It runs the job container of ci.yml.
#
# lint has the fast checks that a draft pull request runs, in one job, instead of the tiers. noRetry
# has the checks whose job is not retried after a failed build, because a retry could hide a real
# finding: a data race in go-race.
{ lib, names }:
let
  examples = [ "example-extensions" ];
  e2eLabels =
    lib.listToAttrs (
      map (name: lib.nameValuePair ("e2e:" + lib.removePrefix "e2e-" name) [ name ]) (
        lib.filter (lib.hasPrefix "e2e-") names
      )
    )
    // {
      "e2e:examples" = examples;
      "e2e:release" = lib.filter (lib.hasPrefix "release-image-") names;
      "e2e:race" = [ "go-race" ];
      "e2e:container" = [ ];
    };
  tiers = {
    fast = [
      "api-generated"
      "chrony-dhcp"
      "ci-tiers"
      "deepcopy-generated"
      "docs"
      "docs-generated"
      "eval"
      "eval-kinds"
      "go-input-pins"
      "go-lint"
      "go-unit"
      "module-paths"
      "nix-lint"
      "noexec-mounts"
      "quick-start"
      "renovate"
      "release-eval"
      "security-insights"
      "unit-sandbox"
      "workflows"
    ];
    images = [
      "bootspec"
      "fixtures"
      "image-checker"
      "image-contract"
      "image-oci"
      "image-size"
      "image-tests"
      "kernel-modules"
      "module-policy"
      "no-shell"
      "no-shell-calls"
      "release-container"
      "rules"
      "sbom"
    ];
    e2e = lib.concatLists (lib.attrValues e2eLabels);
  };
  lint = [
    "ci-tiers"
    "go-lint"
    "nix-lint"
    "renovate"
    "workflows"
  ];
  noRetry = [ "go-race" ];
  notFast = lib.subtractLists tiers.fast lint;
  listed = lib.concatLists (lib.attrValues tiers);
  unlisted = lib.subtractLists listed names;
  unknown = lib.subtractLists names (listed ++ noRetry);
  twice = lib.filter (name: lib.count (n: n == name) listed > 1) (lib.unique listed);
in
assert lib.assertMsg (
  unlisted == [ ]
) "nix/checks/tiers.nix puts these checks in no tier: ${toString unlisted}";
assert lib.assertMsg (
  unknown == [ ]
) "nix/checks/tiers.nix lists these names, which are no checks: ${toString unknown}";
assert lib.assertMsg (
  twice == [ ]
) "nix/checks/tiers.nix puts these checks in more than one tier: ${toString twice}";
assert lib.assertMsg (
  notFast == [ ]
) "nix/checks/tiers.nix lists these lint checks, which are no fast checks: ${toString notFast}";
tiers // { inherit e2eLabels lint noRetry; }

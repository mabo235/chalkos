#!/usr/bin/env bash
# Turns the nightly run's vulnix reports into the body of the issue that lists the high-score
# matches.
#
#   vulnix-issue.sh REPORTS PREVIOUS NEW
#
# - REPORTS is a directory with a vulnix JSON report per image, named after the image.
# - PREVIOUS is the body of the last such issue.
# - NEW receives the rows that PREVIOUS does not list. When it stays empty, the issue is not updated.
#
# The body with every row goes to standard output. It has one row per image, package and CVE with a
# CVSS v3 score of 7 or more. vulnix leaves whitelisted matches out of affected_by.
set -euo pipefail

reports=$1 previous=$2 new=$3

rows=$(for report in "$reports"/*.json; do
  jq -r --arg image "$(basename "$report" .json)" '.[] | (.pname // .name) as $package
    | .cvssv3_basescore as $scores
    | .affected_by[] | select(($scores[.] // 0) >= 7)
    | "| \($image) | \($package) | \(.) | \($scores[.]) |"' "$report"
done | sort -u)

: >"$new"
while IFS= read -r row; do
  [ -n "$row" ] || continue
  # The key is the image, package and CVE, so a changed score does not make a row new.
  key=${row% | *}
  if ! grep -qF -- "$key |" "$previous"; then
    echo "$row" >>"$new"
  fi
done <<<"$rows"

cat <<EOF
vulnix matches these CVEs with a CVSS v3 score of 7 or more to the packages of the release images,
and \`.github/vulnix-whitelist.toml\` does not hold them. Update nixpkgs to fix a real match, or add
one that does not apply to the whitelist with its reason. The nightly run adds a comment for each
new match; closing the issue acknowledges the matches it lists.

| Image | Package | CVE | CVSS v3 |
| --- | --- | --- | ---: |
$rows
EOF

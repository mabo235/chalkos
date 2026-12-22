#!/usr/bin/env bash
# Releases the cluster's images from a checkout of the tag v<version>. Run it in the flake's
# directory, logged in to the registry with docker login. For each package <image>-oci of the flake
# it:
#
# 1. builds the OCI layout,
# 2. signs it for Secure Boot, if DB_KEY_FILE and DB_CERT_FILE are set to the db key and
#    certificate and the format supports signing,
# 3. pushes it to $REGISTRY/<image>:<tag>,
# 4. signs the pushed digest with cosign, if COSIGN_KEY is set to a key or COSIGN_KEYLESS=1. It also
#    signs the manifests that refer to the image, such as a container image's contract.
#
# images.txt then lists each image's reference with its digest.
set -euo pipefail

: "${REGISTRY:?set REGISTRY to the registry and path to push to, such as registry.example.com/cluster}"

tag=$(git describe --tags --exact-match)
version=$(nix eval --raw --file version.nix)
if [ "$tag" != "v$version" ]; then
  echo "error: the commit is tagged $tag, but version.nix names $version" >&2
  exit 1
fi
if [ -n "$(git status --porcelain)" ]; then
  echo "error: the checkout has changes; the images would record a dirty revision" >&2
  exit 1
fi

images=$(nix eval --json --no-update-lock-file .#packages.x86_64-linux --apply builtins.attrNames |
  jq -r '.[] | select(endswith("-oci")) | rtrimstr("-oci")')
if [ -z "$images" ]; then
  echo "error: the flake has no package named <image>-oci" >&2
  exit 1
fi

work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
nix build --inputs-from . -o "$work/chalkbuild" chalkos#chalkbuild
chalkbuild=$work/chalkbuild/bin/chalkbuild

: >images.txt
for name in $images; do
  repository=$REGISTRY/$name
  layout=$work/$name
  nix build --print-build-logs -o "$layout" ".#$name-oci"
  # Older versions call this field secureBoot. Do not use //, which would skip a value of false.
  info=$("$chalkbuild" inspect --json "$layout")
  secure_boot=$(jq -r 'if has("secureBootCapable") then .secureBootCapable else .secureBoot end' <<<"$info")
  referrers=$(jq -r '.referrers | if type == "array" then map(.digest | if type == "string" then . else error("a referrer names no digest") end) else error("chalkbuild inspect reports no referrers array") end | .[]' <<<"$info")
  case $secure_boot in
    true | false) ;;
    *)
      echo "error: chalkbuild inspect reports signing capability $secure_boot for $name, neither true nor false" >&2
      exit 1
      ;;
  esac
  if [ -n "${DB_KEY_FILE:-}" ] && [ "$secure_boot" = true ]; then
    "$chalkbuild" sign --key "$DB_KEY_FILE" --cert "$DB_CERT_FILE" "$layout" "$work/$name-signed"
    layout=$work/$name-signed
  fi
  pushed=$("$chalkbuild" push "$layout" "$repository:$tag")
  digest=${pushed#"$repository@"}
  signed=("$pushed")
  for referrer in $referrers; do
    signed+=("$repository@$referrer")
  done
  for reference in "${signed[@]}"; do
    if [ -n "${COSIGN_KEY:-}" ]; then
      cosign sign --yes --key "$COSIGN_KEY" "$reference"
    elif [ "${COSIGN_KEYLESS:-}" = 1 ]; then
      cosign sign --yes "$reference"
    fi
  done
  echo "$repository:$tag@$digest" | tee -a images.txt
done

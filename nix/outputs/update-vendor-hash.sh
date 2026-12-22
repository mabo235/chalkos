# update-vendor-hash sets the vendorHash in nix/overlay/build-go-program.nix, which the Go programs
# share. Run it in the root of the chalkos repository after a change of go.mod or go.sum.
#
# It builds the module download with lib.fakeHash and writes back the hash that the build reports.
# With the old hash, Nix could reuse an outdated download from the store. A second run changes
# nothing. It needs network access to the Go module proxy and uses the nix on the caller's PATH.

file=nix/overlay/build-go-program.nix
if [[ ! -f $file || ! -f go.mod ]]; then
  echo "error: update-vendor-hash runs in the root of the chalkos repository" >&2
  exit 1
fi
pattern='^(\s*vendorHash = ")(sha256-[A-Za-z0-9+/=]+)(";)$'
old=$(grep -P "$pattern" "$file" | sed -E "s|$pattern|\2|")
if [[ -z $old ]]; then
  echo "error: $file sets no vendorHash" >&2
  exit 1
fi
setHash() {
  sed -i -E "s|$pattern|\1$1\3|" "$file"
}
work=$(mktemp -d)
# Written to the file on exit: the old hash if the build fails, or the new one once the build has
# reported it.
hash=$old
trap 'setHash "$hash"; rm -rf "$work"' EXIT
setHash sha256-AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=

if nix build --no-link .#chalkctl.goModules 2>"$work/log"; then
  echo "error: the module download built with the fake hash" >&2
  exit 1
fi
new=$(sed -nE 's/^\s*got:\s*(sha256-[A-Za-z0-9+/=]+)$/\1/p' "$work/log" | tail -n 1)
if [[ -z $new ]]; then
  cat "$work/log" >&2
  echo "error: the module download failed without a hash mismatch" >&2
  exit 1
fi
hash=$new
if [[ $new == "$old" ]]; then
  echo "vendorHash: $new, unchanged"
else
  echo "vendorHash: $new"
fi

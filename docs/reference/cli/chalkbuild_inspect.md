---
title: "chalkbuild inspect"
description: "Report the image of an OCI image layout through its format"
---

# chalkbuild inspect

```sh
chalkbuild inspect <layout dir> [flags]
```

Read an OCI layout written by chalkbuild oci, sign or pull --layout. Report the image ID,
name, platform, architecture, root hash, metadata version, manifest and contract digests,
and each referrer. The root hash identifies the dm-verity store on disk images. For test
containers it identifies the system store path. Revision and tag describe build provenance.

With --json, use secureBootCapable to decide whether chalkbuild sign supports this format.
The legacy secureBoot boolean remains an alias for secureBootCapable. Both can be true
for an unsigned image.

On disk images, signatureVerification starts as unknown. With --cert, inspect checks both
the UKI and boot loader against the supplied PEM certificates. A successful check reports
verified. A rejected signature reports failed. If the check cannot run, the result stays
unknown. A requested check that cannot succeed exits nonzero, even when a report is printed.

Machine trust depends on the target firmware's allow and revocation databases. Inspect
does not read them, so machineTrust stays unknown. On containers, signatureVerification
and machineTrust are both notApplicable.

## Flags

| Flag | Type | Default | Description |
| --- | --- | --- | --- |
| `--cert`{ #flag-cert } | string | — | Verify the UKI and boot loader against the Secure Boot db certificates in this PEM file. |
| `--json`{ #flag-json } | boolean | `false` | Print the report as one JSON object. |

## Examples

```sh
chalkbuild inspect oci/lab-container

# Verify both boot files against a certificate before publishing.
chalkbuild inspect --json --cert db.crt oci/node-metal-signed

# Sign every referrer of a pushed image with cosign.
for digest in $(chalkbuild inspect --json oci/lab-container | jq -r '.referrers[].digest'); do
  cosign sign --yes "ghcr.io/example/lab-container@$digest"
done
```

## See also

- [chalkbuild](chalkbuild.md): Prepare the images Nix builds for a chalkos cluster's nodes

---
title: "chalkbuild index"
description: "Offer pushed images of several architectures under one tag"
---

# chalkbuild index

```sh
chalkbuild index <reference> <image reference>... [flags]
```

Joins images of several architectures into one OCI image index and pushes it under a tag. Each
node and docker pull then get the image for their architecture from that one reference. chalkbuild
pull gets the x86-64 image on every machine, unless --arch arm64 is given. The command prints the
index's reference by digest, which cluster files can name as an image's oci source.

Push each image first, by chalkbuild push, to the repository of the index. The images keep their
digests, signatures, contracts and SBOMs. They must be the same image built from the same revision,
one for each architecture; the command refuses anything else. The order in which you name them does
not change the index's digest.

Older versions of chalkctl and chalkbuild refuse an index. Upgrade them before you move a tag they
use to one. The chalkos controller does not support an index yet: keep the tags it uses on a single
image. Nodes need no upgrade: they are always given the digest of one image.

chalkbuild reads no cluster files, so the Mirror and Registry documents that tell nodes how to
pull play no part here. chalkbuild authenticates with the credentials docker login stores in
docker's config, or with its credential helpers. It reaches a
registry over plain HTTP at localhost with a port, at a name ending in .localhost, at 127.0.0.1, at
::1, or at a private (RFC 1918) address, after HTTPS fails there, and any other registry over HTTPS
alone. --client-file names a client file, as chalkctl client new writes it, whose certificate
chalkbuild presents when the registry asks for one, as the chalkos-k8s cluster registry does. The
client file's cluster CA verifies the registry beside the system's roots, so a cluster's own
registry, whose certificate that CA issued, needs nothing more. --ca names a PEM file of the CA
certificates that verify the registry in place of both, for a registry of a private CA of its
own.

## Flags

| Flag | Type | Default | Description |
| --- | --- | --- | --- |
| `--ca`{ #flag-ca } | string | — | PEM file of the CA certificates that verify the registry, in place of the system's roots and the client file's cluster CA. |
| `--client-file`{ #flag-client-file } | string | — | Client file, as chalkctl client new writes it, whose certificate is presented to a registry that asks for one and whose cluster CA verifies the registry beside the system's roots. |

## Examples

```sh
chalkbuild push oci/node-metal-x86-64 ghcr.io/example/node-metal:v1.5.0-x86-64
chalkbuild push oci/node-metal-arm64 ghcr.io/example/node-metal:v1.5.0-arm64
chalkbuild index ghcr.io/example/node-metal:v1.5.0 \
  ghcr.io/example/node-metal:v1.5.0-x86-64 ghcr.io/example/node-metal:v1.5.0-arm64
```

## See also

- [chalkbuild](chalkbuild.md): Prepare the images Nix builds for a chalkos cluster's nodes

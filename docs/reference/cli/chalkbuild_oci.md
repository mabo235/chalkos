---
title: "chalkbuild oci"
description: "Write an image directory as an OCI image layout"
---

# chalkbuild oci

```sh
chalkbuild oci <image dir> <layout dir> [flags]
```

Writes an image directory, as nix build makes it, as an OCI image layout, in the format that
stores the platform its metadata.json names; an image's oci attribute runs this command. The
layout directory must not exist; when anything fails, or Ctrl-C stops the command, it is removed
again. The command needs no secrets file or client file. It prints the digest of the image's
manifest and of each manifest that refers to it.

A node image, of the disk format, is one manifest of the artifact type
application/vnd.chalkos.image.v1. Its config is the image's header: its ID, root hash,
architecture, platform, revision and tag. Its layers, uncompressed, are the store data the root
hash covers, the hash tree, the UKI, the boot loader and the contract, a tar of metadata.json,
schemas/, repart.d/ and the optional contract files. Its annotations include the git
revision and tag. Its image directory holds the whole image and takes no --stream.

A container image's build writes its image directory to result/image and its runnable image as a
program, result/stream, which writes it as a docker archive and which --stream names. The layout
then holds two manifests: the runnable image, with its layers gzipped and the annotations
metadata.json names, and the image's contract as its OCI referrer, of the artifact type
application/vnd.chalkos.image.contract.v1. The runnable manifest names the format, the image's
name and root hash, and the digest of the contract layer, which pins the contract. chalkbuild
push pushes both.

The image's oci build passes each chalkos.imageDirectory.contractFiles entry with
--contract-file name=path. The command checks that the decoded contract contains the file
under that name with the same bytes as its source. This flag never adds files to the layer.

The same build and the same chalkbuild always write the same layout.

## Flags

| Flag | Type | Default | Description |
| --- | --- | --- | --- |
| `--contract-file`{ #flag-contract-file } | list of string | — | Check a declared name=path against the decoded OCI contract before publishing the layout (repeat for each file). |
| `--stream`{ #flag-stream } | string | — | The program that writes a container image's runnable image as a docker archive: its build's stream. |

## Examples

```sh
chalkbuild oci images/node-metal oci/node-metal

# A container image's build.
chalkbuild oci --stream result/stream result/image oci/lab-container
```

## See also

- [chalkbuild](chalkbuild.md): Prepare the images Nix builds for a chalkos cluster's nodes

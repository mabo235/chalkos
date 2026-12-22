---
title: "chalkbuild compare"
description: "Compare two image directories' config kinds and effective defaults"
---

# chalkbuild compare

```sh
chalkbuild compare PREVIOUS CANDIDATE [EXAMPLE.yaml ...] [flags]
```

Compare schemas by group and kind. Check saved YAML documents independently against each image. Review CEL and references separately with full config validation. No document is rewritten.

## Flags

| Flag | Type | Default | Description |
| --- | --- | --- | --- |
| `--check`{ #flag-check } | boolean | `false` | Fail on breaking changes, unverified patterns or formats, rejected examples or changed effective values. |
| `--json`{ #flag-json } | boolean | `false` | Write the report as JSON. |

## Examples

```sh
chalkbuild compare --check ./previous ./result examples/node.yaml
```

## See also

- [chalkbuild](chalkbuild.md): Prepare the images Nix builds for a chalkos cluster's nodes

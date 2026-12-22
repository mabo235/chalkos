---
title: "Choose an extension API"
description: "Decide what belongs in the image and when a client needs Go, then check a Rack document and simulate a blocked upgrade"
---

# Choose an extension API

Start with the image. An operator can use the standard CLI or controller to manage the
same bare-metal and VM images. Choose the smallest interface that covers the change.

| What you need | Where to put it |
| --- | --- |
| Accept new config and supply defaults | Declare a [kind](declare-a-kind.md) in a NixOS module. Add [CEL rules](guard-changes.md) for changes that depend on the running config. |
| Restart a service when its input changes | Declare an [effect](react-to-changes.md) alongside the service. |
| Read live state or run an action on a node | Ship a [hook](write-a-hook.md) in the image. A hook written with `pkg/hook` runs on the node. The operator can keep the standard client. |
| Order waves, require quorum or wait for readiness | Declare [orchestration](orchestrate-a-flavor.md) in the image. The engine reads the descriptor and calls its hooks. |
| Build a controller or check config in your own program | Import `github.com/chalkos-dev/chalkos/pkg/sdk`. The core works without the router or Kubernetes repositories. |
| Filter documents in the client or link a validator into it | Implement `flavor.Flavor` and the relevant optional interface, such as `flavor.Documents` or `flavor.Validators`, from `pkg/sdk/flavor`. Build the client with that implementation and pass it in a `flavor.Set`. |

## Follow one document

The [Rack module](https://github.com/chalkos-dev/chalkos/blob/main/examples/extensions/rack.nix)
in the extensions example declares `Rack` and restarts `rack-location.service` when its
input changes. The node also checks the surveyed location when the fact is available.

??? example "Rack kind, effect and service"

    ```nix
    --8<-- "examples/extensions/rack.nix"
    ```

For a registry image, read a digest-pinned reference with `ociimage.Read(ctx, ref, nil)`,
then pass the artifact to `sdk.ArtifactContract(nil, artifact)`. Use `sdk.DirectoryContract`
for a build directory and `sdk.NodeContract` for the running image. A nil flavor set loads
the contract without any linked validators.

The examples use a small offline artifact and a non-secret fixture. Parse the document,
redact it and call `CheckRedacted` to validate the set and fill defaults. Call
`sdk.CheckRules` with the previous redacted documents when available. An empty previous
set skips field rules that read `oldSelf`. For a complete node configuration, use
`sdk.Check`. The node still decides checks that need live facts or image programs.

```go
--8<-- "pkg/sdk/example_test.go"
```

The empty location fails at the config stage. Use `errors.As` for the local refusal and
`sdk.Refused` to identify a lasting refusal even across RPC. Stop retrying an unchanged
request on a lasting refusal. Classify other errors separately before retrying.
Keep raw documents and delivery payloads out of logs.

## Block an unsafe upgrade

The simulator uses the example database descriptor in its `acmedb` bundle. Its quorum
gate runs before the drain. Deny the first voter permission to leave and assert that
the engine called the gate, failed the run and drained or rebooted no node.

```yaml
--8<-- "pkg/sdk/sim/testdata/blocked.yaml"
```

Run these checks at the root of the Chalkos checkout with the project's Go toolchain.

```sh
nix develop --command go test ./pkg/sdk ./pkg/sdk/sim -run '^(Example|TestBlockedUpgrade)'
nix build --no-link .#checks.x86_64-linux.example-extensions
```

## Upgrade a consumer

Pin the Go module in `go.mod` and the image input in `flake.lock` to the same core release.
Treat pre-1.0 SDK upgrades as potentially breaking. Use the exported entry points above,
handle an unsupported descriptor version as an error and avoid parsing CLI text or error
messages. On each bump, compile your client and rerun its fixtures and simulations.
Core CI runs these Go examples in `go-unit`. The `example-extensions` check builds the
Rack image against the same checkout and validates the example node documents.

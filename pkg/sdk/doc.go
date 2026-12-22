// Package sdk is shared by chalkctl and other clients of chalkd. It covers:
//
//   - admin credentials from a cluster's secrets
//   - connections to nodes in maintenance mode and in normal mode
//   - the contract of an image, and the check of a node's config against it as the node would do it
//   - the expiry of a cluster's CAs
//
// An image declares kinds, effects, hooks and orchestration. Clients can read its contract with
// [ArtifactContract] or [DirectoryContract] without linking a flavor. For optional in-process
// behavior, implement the interfaces in github.com/chalkos-dev/chalkos/pkg/sdk/flavor and pass the
// implementations in a flavor.Set. See docs/build/extension-sdk.md.
package sdk

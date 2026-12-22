package flavor

import sdkflavor "github.com/chalkos-dev/chalkos/pkg/sdk/flavor"

// NodeError is an error about a node. It is an alias of sdkflavor.NodeError.
type NodeError = sdkflavor.NodeError

// Named and Unnamed put a node's name into an error, see sdkflavor.Named and sdkflavor.Unnamed.
var (
	Named   = sdkflavor.Named
	Unnamed = sdkflavor.Unnamed
)

package runsetup

import (
	"context"

	"github.com/chalkos-dev/chalkos/pkg/client"
	"github.com/chalkos-dev/chalkos/pkg/sdk/flavor"
)

// Nodes is a flavor.Nodes that dials an installed node anew for each call.
type Nodes struct {
	Of flavor.Cluster
	// Check, when set, can refuse a node before it is dialled, such as one that is not in the
	// cluster. Its error is returned unchanged.
	Check func(node string) error
	// Dial connects to an installed node.
	Dial func(ctx context.Context, node string) (*client.Conn, error)
	// Hints are passed to client.Describe, which words the errors of calls.
	Hints client.Hints
}

var _ flavor.Nodes = Nodes{}

// Cluster returns the cluster that the nodes belong to.
func (n Nodes) Cluster() flavor.Cluster { return n.Of }

// Call runs fn on a connection to the node and closes the connection. The error includes the node's
// name and is worded by client.Describe. If the connection failed, the error is marked as not sent.
func (n Nodes) Call(ctx context.Context, node string, fn func(conn *client.Conn) error) error {
	if n.Check != nil {
		if err := n.Check(node); err != nil {
			return err
		}
	}
	conn, err := n.Dial(ctx, node)
	if err != nil {
		// fn never ran, so nothing reached the node.
		return flavor.Named(node, client.Unsent(err))
	}
	defer conn.Close()
	return flavor.Named(node, client.Describe(fn(conn), n.Hints))
}

// ViaFirst calls fn on the first of the named nodes that answers. See flavor.ViaFirst.
func (n Nodes) ViaFirst(ctx context.Context, names []string, next func(error) bool, fn func(conn *client.Conn) error) (string, error) {
	return flavor.ViaFirst(ctx, n.Call, names, next, fn)
}

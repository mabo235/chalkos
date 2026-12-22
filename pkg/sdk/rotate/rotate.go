// Package rotate contains what chalkctl rotate and the controller both need around
// rotation.Driver.Step. It lists a cluster's nodes for the driver, and decides when a rotation has
// waited too long for them.
package rotate

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/chalkos-dev/chalkos/pkg/poll"
	"github.com/chalkos-dev/chalkos/pkg/sdk/deliver"
	sdkflavor "github.com/chalkos-dev/chalkos/pkg/sdk/flavor"
	sdkmaterials "github.com/chalkos-dev/chalkos/pkg/sdk/materials"
	"github.com/chalkos-dev/chalkos/pkg/sdk/rotation"
)

// Nodes returns the cluster's nodes for the driver: the coordinators first, then the others, each
// group sorted by name. Each node has its documents and the declarations of its image, as the
// cluster documents say. Revoked nodes are included, as the driver leaves them out itself.
func Nodes(c *deliver.Cluster) ([]rotation.Node, error) {
	names, err := inOrder(c)
	if err != nil {
		return nil, err
	}
	var nodes []rotation.Node
	for _, name := range names {
		docs, err := c.Documents(name)
		if err != nil {
			return nil, err
		}
		ct, err := c.ImageContract(name)
		if err != nil {
			return nil, err
		}
		d, err := ct.Declarations()
		if err != nil {
			return nil, err
		}
		nodes = append(nodes, rotation.Node{Name: name, Documents: docs, Declarations: d})
	}
	return nodes, nil
}

// inOrder returns the names of the cluster's nodes: the coordinators first, then the others, each
// group sorted by name.
func inOrder(c *deliver.Cluster) ([]string, error) {
	var first, rest []string
	for _, name := range c.NodeNames() {
		ok, err := Coordinator(c, name)
		if err != nil {
			return nil, err
		}
		if ok {
			first = append(first, name)
		} else {
			rest = append(rest, name)
		}
	}
	return append(first, rest...), nil
}

// Coordinator reports whether the node is a coordinator in the cluster's documents. The cluster's
// flavors decide. If none of them declares roles, the descriptor of the node's image decides.
func Coordinator(c *deliver.Cluster, name string) (bool, error) {
	roles := sdkflavor.Hooks[sdkflavor.Roles](c.Flavors())
	if len(roles) == 0 {
		comp, err := c.Descriptor(name)
		if err != nil || comp == nil {
			return false, err
		}
		docs, err := c.Documents(name)
		if err != nil {
			return false, err
		}
		return sdkmaterials.DescriptorRole(comp, name, docs).Coordinator, nil
	}
	declared := false
	for _, r := range roles {
		role, err := r.DeclaredRole(c, name)
		if err != nil {
			return false, err
		}
		declared = declared || role.Coordinator
	}
	return declared, nil
}

// Waits tracks the nodes a rotation waits for, and since when it has waited for the same thing.
type Waits struct {
	// timeout limits how long to wait for one thing. silence limits how long a node may fail to
	// answer when the driver needs an answer before it can send the node anything.
	timeout, silence time.Duration
	since            map[string]*waited
}

type waited struct {
	what   string
	at     time.Time
	silent poll.Sustained
}

// NewWaits returns the Waits of a rotation with this timeout and silence.
func NewWaits(timeout, silence time.Duration) *Waits {
	return &Waits{timeout: timeout, silence: silence, since: map[string]*waited{}}
}

// Stop returns an error if the rotation should end, and nil if it should keep waiting. The rotation
// ends if a delivery failed, a node was waited for longer than the timeout, or a node did not
// answer for the silence. The error lists every such node.
//
// A failed delivery ends the rotation after the Step that tried every node. Stop does not wait for
// the other nodes to confirm, since the next Step looks at them again. Stop reads time.Now, so a
// synctest bubble fakes both limits.
func (w *Waits) Stop(waits []rotation.NodeWait) error {
	now := time.Now()
	seen := map[string]bool{}
	var failed []string
	for _, n := range waits {
		seen[n.Node] = true
		if n.Failed {
			failed = append(failed, sdkflavor.Named(n.Node, n.Err).Error())
			continue
		}
		s := w.since[n.Node]
		if s == nil || s.what != n.What {
			s = &waited{what: n.What, at: now, silent: poll.Sustained{Window: w.silence}}
			w.since[n.Node] = s
		}
		if !n.Unanswered {
			s.silent.Reset()
		}
		switch {
		case n.Unanswered && s.silent.Holds():
			// The message already has the node's name, so it is removed from the error.
			failed = append(failed, sdkflavor.Named(n.Node, fmt.Errorf("%s does not answer: %w", n.Node, sdkflavor.Unnamed(n.Node, n.Err))).Error())
		case now.Sub(s.at) >= w.timeout:
			failed = append(failed, sdkflavor.Named(n.Node, fmt.Errorf("waiting for %s: %w", n.What, n.Err)).Error())
		}
	}
	for name := range w.since {
		if !seen[name] {
			delete(w.since, name)
		}
	}
	if len(failed) > 0 {
		return errors.New(strings.Join(failed, "; "))
	}
	return nil
}

// Package flavor has the parts of a flavor that every program shares: the SDK, chalkctl, chalkd and
// the console. They find a flavor's optional parts by type assertion on a Flavor. Each program's
// adapter package adds only what needs that program's runtime, such as chalkd's Node, chalkctl's
// commands and terminal, and the console's TUI.
//
// This package may import only low-level packages, because pkg/sdk, pkg/sdk/rotation and every
// flavor's own packages import it.
package flavor

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/chalkos-dev/chalkos/pkg/client"
	"github.com/chalkos-dev/chalkos/pkg/config"
	"github.com/chalkos-dev/chalkos/pkg/outputs"
	"github.com/chalkos-dev/chalkos/pkg/schema"
)

// Flavor is the part of a flavor that every program shares.
type Flavor interface {
	// Name returns the flavor's name, as in /etc/chalkos/flavor and in a node's Info.
	Name() string
}

// Set is the flavors that a program knows. The zero Set works with plain images.
type Set []Flavor

// Check returns an error if two flavors have the same name.
func (s Set) Check() error {
	seen := map[string]bool{}
	for _, f := range s {
		if seen[f.Name()] {
			return fmt.Errorf("two flavors are called %s", f.Name())
		}
		seen[f.Name()] = true
	}
	return nil
}

// Hooks returns the flavors of s that implement the part T, in the set's order.
func Hooks[T any](s Set) []T {
	var list []T
	for _, f := range s {
		if h, ok := f.(T); ok {
			list = append(list, h)
		}
	}
	return list
}

// NodeDocuments returns those of docs that a node gets, after every flavor's Documents filter.
func (s Set) NodeDocuments(docs []config.Document) []config.Document {
	for _, d := range Hooks[Documents](s) {
		docs = d.NodeDocuments(docs)
	}
	return docs
}

// Validators is a flavor that links the Go code of its images' validator programs. They run
// in-process wherever config is checked against a node's image, so that bad config is refused
// before it reaches the node. The image then runs its own programs, and their result decides.
type Validators interface {
	// Validators returns the flavor's validators that an image with these schemas runs, under the
	// names that the image uses. It returns none for an image without the flavor's kinds.
	Validators(s *schema.Schemas) []outputs.LinkedValidator
}

// Documents is a flavor that filters the documents that a node gets.
type Documents interface {
	// NodeDocuments returns the documents of a node's files that the node gets, as docs itself or a
	// new slice. It must not change any document.
	NodeDocuments(docs []config.Document) []config.Document
}

// Roles is a flavor whose nodes have different roles in its cluster, which change how a rollout
// treats them.
type Roles interface {
	// DeclaredRole reads the node's role from the cluster's documents, with its Names and whether
	// it is a Coordinator. It does not know whether the node already serves the cluster, so Member
	// and Held are not set.
	DeclaredRole(c Cluster, node string) (Role, error)
	// ObservedRole asks the node on conn for its role.
	ObservedRole(ctx context.Context, conn *client.Conn) (Role, error)
}

// Role is a node's role in its flavor's cluster.
type Role struct {
	// Names are the flavor's names for the role, such as "controlplane".
	Names []string
	// Coordinator is set for a node that acts for the others. Coordinators go first, one at a time.
	Coordinator bool
	// Member is set for a node that serves the cluster. A rollout releases it only once it serves
	// the cluster again, and keeps it held if it fell back.
	Member bool
	// Held completes the phrase "it stays" for a held member, for example "cordoned".
	Held string
}

// NodeIssuerHolders is a flavor in which some nodes hold the node issuer and renew node
// certificates with it, such as Kubernetes's control planes.
type NodeIssuerHolders interface {
	// NodeIssuerHolders returns the cluster's nodes that hold the node issuer.
	NodeIssuerHolders(c Cluster) []string
}

// ClusterChecks is a flavor that checks a cluster's nodes together.
type ClusterChecks interface {
	// CheckCluster returns an error if the documents of the cluster's nodes do not fit together,
	// for example if nodes of one cluster describe it differently.
	CheckCluster(c Cluster) error
	// ClusterWarnings returns warnings about the documents of the cluster's nodes taken together,
	// for example about a setting whose default leaves the cluster open.
	ClusterWarnings(c Cluster) []string
}

// Cluster is what a program knows about a cluster. It may come from chalkctl's cluster files or a
// rotation's nodes, and later from a fleet's documents.
type Cluster interface {
	// Name returns the cluster's name for messages.
	Name() string
	// Partial reports whether the cluster is known without its nodes' documents.
	Partial() bool
	// NodeNames returns the cluster's nodes in name order, or none for a partial cluster.
	NodeNames() []string
	// Documents returns the node's documents after Set.NodeDocuments, or none for a partial
	// cluster. Callers must not change them.
	Documents(node string) ([]config.Document, error)
}

// Nodes reaches a cluster's nodes with one set of credentials.
type Nodes interface {
	// Cluster returns the cluster of these nodes.
	Cluster() Cluster
	// Call runs fn on a connection to the installed node and adds the node's name to fn's error.
	Call(ctx context.Context, node string, fn func(conn *client.Conn) error) error
	// ViaFirst calls fn on each of names in turn until one answers, and returns that node. It moves
	// on to the next node if next accepts the error. The returned error has the name of the node it
	// came from.
	ViaFirst(ctx context.Context, names []string, next func(error) bool, fn func(conn *client.Conn) error) (string, error)
}

// ViaFirst implements Nodes.ViaFirst with Nodes.Call, given as call. It calls fn on each of names
// in turn until one answers, and returns that node. It moves on to the next node if next accepts
// the error. The returned error has the name of the node it came from.
func ViaFirst(ctx context.Context, call func(context.Context, string, func(*client.Conn) error) error, names []string, next func(error) bool, fn func(conn *client.Conn) error) (string, error) {
	if len(names) == 0 {
		return "", errors.New("no node to ask")
	}
	var last error
	for _, name := range names {
		err := call(ctx, name, fn)
		if err == nil {
			return name, nil
		}
		last = Named(name, err)
		if !next(err) {
			return "", last
		}
	}
	return "", fmt.Errorf("none of %s answered: %w", strings.Join(names, ", "), last)
}

// Fetch returns a callback for Call and ViaFirst that runs rpc and stores its response in *msg.
func Fetch[T any](msg **T, rpc func(conn *client.Conn) (*T, error)) func(conn *client.Conn) error {
	return func(conn *client.Conn) error {
		res, err := rpc(conn)
		if err == nil {
			*msg = res
		}
		return err
	}
}

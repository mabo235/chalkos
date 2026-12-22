// Package flavor defines how chalkctl's flavors plug in. A program passes its Plugins to
// chalkctl.New. A Plugin adds features through the optional interfaces below, which chalkctl finds
// by type assertion, and reaches nodes through Host. The doc of each interface says whether
// chalkctl asks every known plugin or only the plugin of the flavor in a node's Info.
//
// A plugin's Flavor is its SDK flavor, with the optional interfaces of pkg/sdk/flavor. chalkctl
// calls these itself or passes them to the SDK. They cover image facts, linked validators, the
// filter of a node's documents, the payloads of a delivery, roles and cluster checks.
package flavor

import (
	"context"
	"crypto/tls"
	"io"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"github.com/chalkos-dev/chalkos/pkg/client"
	"github.com/chalkos-dev/chalkos/pkg/clustersecrets"
	"github.com/chalkos-dev/chalkos/pkg/materials"
	"github.com/chalkos-dev/chalkos/pkg/pki"
	sdkflavor "github.com/chalkos-dev/chalkos/pkg/sdk/flavor"
)

// Plugin is what chalkctl adds for a flavor.
type Plugin interface {
	// Flavor returns the part of the flavor that all programs share. Its Name is the flavor's name
	// in a node's Info.
	Flavor() sdkflavor.Flavor
}

// Commands is implemented by a plugin that adds commands. chalkctl asks every plugin it knows.
type Commands interface {
	// Commands returns the flavor's commands by the group they join: "" for chalkctl itself, or a
	// group's name such as "node".
	Commands(h Host) map[string][]*cobra.Command
	// Title returns the title of the flavor's command group in chalkctl's help, such as Kubernetes.
	Title() string
}

// CutoffWarning is implemented by a plugin whose cluster software accepts node credentials that a
// cutoff cannot refuse. For example, the Kubernetes API server accepts kubelet client certificates.
// chalkctl asks the plugin of the flavor of the cluster whose cluster files list the node.
type CutoffWarning interface {
	// CutoffWarning returns a warning about what in the cluster still accepts credentials of the
	// node name issued before cutoff, or "" if nothing does. d are the declarations of the node's
	// image.
	CutoffWarning(cluster, name string, cutoff time.Time, d *materials.Declarations) string
}

// Options is implemented by a plugin that adds flags to the commands that run the orchestration
// engine. The engine.Policy of its SDK flavor reads their values as the run's options. chalkctl
// asks every plugin it knows.
type Options interface {
	// UpgradeOptions registers the flavor's flags for chalkctl upgrade and chalkctl node reboot on
	// fs. The returned function gives their values after parsing, by option name, such as
	// "allowDowntime": "true".
	UpgradeOptions(fs *pflag.FlagSet) func() map[string]string
	// ApplyOptions registers the flavor's flags for chalkctl config apply on fs. The returned
	// function gives their values after parsing, by option name.
	ApplyOptions(fs *pflag.FlagSet) func() map[string]string
}

// Host is what chalkctl gives its plugins' commands.
type Host interface {
	// Stdout returns the standard output of the running command.
	Stdout() io.Writer
	// Stderr returns the standard error of the running command.
	Stderr() io.Writer
	// Table returns a writer that aligns tab-separated columns on standard output. The caller must
	// flush it.
	Table() *tabwriter.Writer
	// Command sets cmd to call run with the environment and streams of the running command.
	Command(cmd *cobra.Command, run func(h Host, ctx context.Context, args []string) error) *cobra.Command
	// Confirm asks on the terminal before a command that declares Meta.Confirms does something
	// destructive. what describes it as a clause, such as "registry delete deletes the tags 1.0 and
	// latest with the digest". The user must answer y or yes, or type typed exactly when it is not
	// empty, such as a node's name. Any other answer is an error. --yes skips the question. Without
	// a terminal and --yes, Confirm fails and tells the user about --yes.
	Confirm(ctx context.Context, what, typed string) error
	// Cluster loads the cluster that the flags select.
	Cluster(ctx context.Context, f ClusterFlags) (Cluster, error)
	// Target returns the node with the credentials of the flags, from the client file or the
	// secrets file. Its address is --address, or else the one in the cluster files.
	Target(ctx context.Context, f NodeFlags, name string) (Target, error)
	// Nodes returns the cluster's nodes with the credentials of the flags. Each node's address
	// comes from --address, or else from the cluster files. A bare --address ADDR belongs to the
	// node via; if via is empty, it is an error.
	Nodes(ctx context.Context, f NodeFlags, via string) (sdkflavor.Nodes, error)
	// Fence is for commands that change the cluster. It takes the cluster's run lock and a fencing
	// token that is newer than the fences on the nodes in read, which are the nodes the command
	// calls. If read is nil, it reads every node the flags reach. Every call made with the returned
	// context carries the token.
	//
	// one is the node of a bare --address, like via of Nodes. what is the command shown in the
	// lock, such as "backup". Call done when the command ends, to release the lock.
	Fence(ctx context.Context, f NodeFlags, one, what string, read []string) (_ context.Context, done func(), err error)
	// Secrets reads the secrets file that the flags select.
	Secrets(ctx context.Context, f SecretsFlags) (clustersecrets.Secrets, error)
	// ClientTLS returns a TLS config with the credentials of the flags, for services of the nodes
	// other than chalkd. It contains the client certificate, and the cluster CAs as the roots that
	// verify the nodes' certificates. role is the role the credentials grant.
	ClientTLS(ctx context.Context, f NodeFlags) (config *tls.Config, role pki.Role, err error)
}

// Cluster is what chalkctl knows about the cluster from its cluster files. Its Documents returns a
// node's documents after the sdkflavor.Documents filter of every flavor chalkctl knows.
type Cluster interface {
	sdkflavor.Cluster
	// RequireNodes returns an error for a partial cluster, for a command that needs the nodes'
	// config.
	RequireNodes(command string) error
}

// Target is a node of the cluster, with the credentials chalkctl uses to reach it.
type Target interface {
	Name() string
	Cluster() Cluster
	// Dial connects to the installed node and verifies it with the cluster CA and its name.
	Dial() (*client.Conn, error)
	// Call runs fn on a connection to the installed node. In fn's error, <node> is replaced with
	// the node's name.
	Call(fn func(conn *client.Conn) error) error
	// Nodes returns the cluster's nodes with the target's credentials. Each node's address comes
	// from --address, or else from the cluster files.
	Nodes() sdkflavor.Nodes
}

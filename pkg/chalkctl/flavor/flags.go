package flavor

import (
	"errors"
	"slices"
	"strings"

	"github.com/spf13/pflag"

	"github.com/chalkos-dev/chalkos/pkg/cli"
	"github.com/chalkos-dev/chalkos/pkg/fleet"
)

// ClusterFlags select the cluster files and the cluster a command operates on.
type ClusterFlags struct {
	// File is --file: a cluster file or a folder of them. If it is empty, the default file is used
	// when it exists. chalkctl fills it from the context in effect before the command runs.
	File string
	// Cluster is -c/--cluster, the cluster the command runs on. If it is empty, the context's
	// cluster is used, unless --file is given. Otherwise the cluster files must have only one
	// Cluster (of Flavor, when set).
	Cluster string
	// Flavor limits the clusters a command without --cluster picks from to those of this flavor.
	// The flavor's own commands set it.
	Flavor string
}

// Register registers -f/--file and -c/--cluster.
func (f *ClusterFlags) Register(fs *pflag.FlagSet) {
	fs.StringVarP(&f.File, "file", "f", "", "cluster file, or a folder whose *.yaml and *.yml files are read in name order, without its subfolders; they name the clusters, their nodes, the nodes' addresses and config files (default the context's file, else "+fleet.DefaultFile+" in the current directory, when it exists)")
	fs.StringVarP(&f.Cluster, "cluster", "c", "", "cluster to operate, of those the cluster files name (default the context's cluster unless --file is given, else the only one)")
}

// SecretsFlags say where the secrets file is and how to decrypt it.
type SecretsFlags struct {
	// Path is --secrets. "-" means standard input.
	Path string
	// Identities are the values of --identity: files with age identities that decrypt the secrets
	// file and age sources.
	Identities []string
	// Cluster points to the cluster flags of the same command. Without --secrets, the secrets file
	// comes from that Cluster's document. It is nil for a command without cluster files.
	Cluster *ClusterFlags
}

// Register registers --secrets and --identity.
func (f *SecretsFlags) Register(fs *pflag.FlagSet) {
	fs.StringVar(&f.Path, "secrets", "", "secrets file path (.age, .enc.*, or plaintext), provider URI, or - for standard input (default the context's secrets, else the spec.secrets.file.path of the command's Cluster)")
	f.RegisterIdentity(fs)
}

// RegisterIdentity registers --identity for commands that read age sources.
func (f *SecretsFlags) RegisterIdentity(fs *pflag.FlagSet) {
	fs.StringArrayVar(&f.Identities, "identity", nil, "file holding an age identity to decrypt the secrets with; may be repeated (default the identities SOPS finds)")
}

// NodeFlags are the flags of a command that reaches a cluster's nodes.
type NodeFlags struct {
	ClusterFlags
	Secrets SecretsFlags
	// Address is --address.
	Address Addresses
	// Client is --client, for commands that can run with a client file.
	Client string
	// RunsDir is --runs-dir, the directory of the cluster's run lock and record. Commands that
	// change nodes or read the record have it.
	RunsDir string
	// TakeOver is --take-over. It allows running a cluster even though its run record says the
	// chalkos controller runs it.
	TakeOver bool
}

// Register registers the flags of a command that needs the secrets file: --file, --cluster, the
// secrets file's flags and --address.
func (f *NodeFlags) Register(fs *pflag.FlagSet) {
	f.ClusterFlags.Register(fs)
	f.Secrets.Cluster = &f.ClusterFlags
	f.Secrets.Register(fs)
	fs.Var(&f.Address, "address", "address of a node's chalkd: ADDR for the one node the command reaches, or NODE=ADDR for any node, where ADDR is host or host:port; may be repeated (default each node's address in the cluster files)")
}

// RegisterClient registers the flags of a command that can run with a client file: those of
// Register and --client.
func (f *NodeFlags) RegisterClient(fs *pflag.FlagSet) {
	f.Register(fs)
	fs.StringVar(&f.Client, "client", "", "client file to authenticate with instead of the secrets file (default the context's credentials, unless --secrets is given)")
}

// RunsDirEnv is the environment variable with the default of --runs-dir.
const RunsDirEnv = "CHALKOSRUNSDIR"

// RegisterRunsDir registers only --runs-dir. It is for commands that read or write the cluster's
// run record without running the cluster, such as chalkctl cluster import.
func (f *NodeFlags) RegisterRunsDir(fs *pflag.FlagSet) {
	fs.StringVar(&f.RunsDir, "runs-dir", "", "directory of the cluster's run lock and run record (default $"+RunsDirEnv+", else runs/ beside the secrets file, else $XDG_STATE_HOME/chalkos/runs)")
}

// RegisterRuns registers --runs-dir and --take-over. It is for commands that read the cluster's run
// record, or that change nodes and therefore take the run lock and a fencing token.
func (f *NodeFlags) RegisterRuns(fs *pflag.FlagSet) {
	f.RegisterRunsDir(fs)
	fs.BoolVar(&f.TakeOver, "take-over", false, "run the cluster although its run record says the chalkos controller runs it, as when the controller's cluster is down; the controller is not told")
}

// Addresses are the values of --address, which may be repeated. A bare ADDR, a host or host:port,
// is the address of the one node the command reaches. NODE=ADDR gives the address of any node of
// the cluster. This is unambiguous because a host never contains "=". The last value for a node
// wins.
type Addresses struct{ values []string }

func (a *Addresses) String() string { return strings.Join(a.values, ",") }

// Type returns the value's form for pflag, which shows it in the help.
func (a *Addresses) Type() string { return "[NODE=]ADDR" }

func (a *Addresses) Set(v string) error {
	node, addr, named := strings.Cut(v, "=")
	if !named {
		addr = v
	}
	if addr == "" || named && node == "" {
		return errors.New("want ADDR or NODE=ADDR")
	}
	a.values = append(a.values, v)
	return nil
}

// Values returns the given values in order.
func (a Addresses) Values() []string { return a.values }

// Bare returns the last ADDR given without a node, or an empty string.
func (a Addresses) Bare() string {
	for _, v := range slices.Backward(a.values) {
		if !strings.Contains(v, "=") {
			return v
		}
	}
	return ""
}

// Named reports whether any value has the form NODE=ADDR.
func (a Addresses) Named() bool {
	return slices.ContainsFunc(a.values, func(v string) bool { return strings.Contains(v, "=") })
}

// Resolve returns the addresses by node. one is the node a bare ADDR belongs to. For a command that
// reaches several nodes it is empty, and a bare ADDR is then an error.
func (a Addresses) Resolve(one string) (map[string]string, error) {
	addresses := map[string]string{}
	for _, v := range a.values {
		node, addr, named := strings.Cut(v, "=")
		if !named {
			if one == "" {
				return nil, cli.Usagef("--address %q: with several nodes, give each node's address as NODE=ADDR", v)
			}
			node, addr = one, v
		}
		addresses[node] = addr
	}
	return addresses, nil
}

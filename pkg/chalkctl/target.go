package chalkctl

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"

	"github.com/spf13/pflag"

	nodev1 "github.com/chalkos-dev/chalkos/pkg/api/node/v1"
	"github.com/chalkos-dev/chalkos/pkg/chalkctl/flavor"
	"github.com/chalkos-dev/chalkos/pkg/cli"
	"github.com/chalkos-dev/chalkos/pkg/client"
	"github.com/chalkos-dev/chalkos/pkg/clustersecrets"
	"github.com/chalkos-dev/chalkos/pkg/sdk"
	"github.com/chalkos-dev/chalkos/pkg/sdk/deliver"
	sdkflavor "github.com/chalkos-dev/chalkos/pkg/sdk/flavor"
	"github.com/chalkos-dev/chalkos/pkg/sdk/runsetup"
)

// nodeFlags are the flags of a command that contacts a cluster's nodes, and what the command needs
// from the cluster.
type nodeFlags struct {
	flavor.NodeFlags
	// needs is the name of a command that needs the nodes' config. Only cluster files contain that
	// config. Without them the command is refused before any credentials are read.
	needs string
}

// target is a node of the cluster and the credentials chalkctl uses to reach it. secrets is empty
// if the credentials are a client file.
type target struct {
	cluster *cluster
	name    string
	creds   *credentials
	secrets clustersecrets.Secrets
	addr    string
	// source describes where addr comes from, for error messages.
	source string
	// nodes is the node set this target belongs to.
	nodes nodeSet
}

// target returns the node called name, reached with the secrets file.
func (a *app) target(ctx context.Context, n nodeFlags, name string) (*target, error) {
	return a.reachOne(ctx, n, name, false)
}

// clientTarget returns the node called name, reached with the secrets file or a client file.
func (a *app) clientTarget(ctx context.Context, n nodeFlags, name string) (*target, error) {
	return a.reachOne(ctx, n, name, true)
}

// reachOne returns the node called name. If clientFile is set, a client file is accepted as well as
// the secrets file.
func (a *app) reachOne(ctx context.Context, n nodeFlags, name string, clientFile bool) (*target, error) {
	s, err := a.reach(ctx, n, name, clientFile)
	if err != nil {
		return nil, err
	}
	return s.target(name)
}

// reach returns the node set of the cluster selected by the flags. The credentials are the secrets
// file or, if clientFile is set, possibly a client file. one is the node that a bare --address ADDR
// applies to. It is empty for a command that contacts several nodes.
func (a *app) reach(ctx context.Context, n nodeFlags, one string, clientFile bool) (nodeSet, error) {
	var named []string
	if one != "" {
		named = []string{one}
	}
	c, err := a.nodeCluster(ctx, n, named...)
	if err != nil {
		return nodeSet{}, err
	}
	if !c.Partial() {
		a.warnHandover(n.NodeFlags, runsName(c))
	}
	addresses, err := n.addresses(c, one)
	if err != nil {
		return nodeSet{}, err
	}
	var creds *credentials
	if clientFile {
		creds, err = a.loadCredentials(ctx, n.Secrets, n.Client)
	} else {
		creds, err = a.loadSecretCredentials(ctx, n.Secrets)
	}
	if err != nil {
		return nodeSet{}, err
	}
	return nodeSet{cluster: c, creds: creds, addresses: addresses, release: a.releases}, nil
}

// addresses returns the addresses from --address by node name. It refuses NODE=ADDR if the node is
// in none of the cluster files' clusters, or in a different cluster from the command's. one is the
// node for a bare ADDR.
func (n nodeFlags) addresses(c *cluster, one string) (map[string]string, error) {
	addresses, err := n.Address.Resolve(one)
	if err != nil {
		return nil, err
	}
	for name := range addresses {
		if !c.Partial() && c.Fleet().Pool(name) == nil {
			if other, err := c.docs.NodeCluster(name); err == nil {
				return nil, cli.Usagef("--address %s=%s: %s is a node of cluster %s, not of %s", name, addresses[name], name, other.Name(), c.name)
			}
		}
		if err := c.Node(name); err != nil {
			return nil, err
		}
	}
	return addresses, nil
}

// nodeCluster loads the cluster selected by the command's flags and nodes. It refuses a partial
// cluster if the command needs the nodes' config.
func (a *app) nodeCluster(ctx context.Context, n nodeFlags, nodes ...string) (*cluster, error) {
	c, err := a.loadCluster(ctx, n.ClusterFlags, nodes...)
	if err != nil {
		return nil, err
	}
	if n.needs != "" {
		if err := c.RequireNodes(n.needs); err != nil {
			return nil, err
		}
	}
	return c, nil
}

// dialInstalled connects to an installed node and requires its certificate to be valid now.
func dialInstalled(t *target) (*client.Conn, error) {
	return dialNode(t, false)
}

// dialNode connects to an installed node. It verifies the node by the cluster CA and its name and,
// with the secrets file, also by the cluster's node issuer. With ignoreValidity it accepts an
// expired node certificate, which only node renew needs.
//
// If the handshake fails with a client file, the error includes the path of that file, because it
// may contain the CA of another cluster. With the secrets file the handshake's own error is
// returned.
func dialNode(t *target, ignoreValidity bool) (*client.Conn, error) {
	roots, err := t.creds.roots()
	if err != nil {
		return nil, err
	}
	trust := sdk.Trust{ClusterCAs: roots, Name: t.name, IgnoreValidity: ignoreValidity, Source: t.source}
	// The secrets file also tells which node issuer and cluster the node's certificate must come
	// from. A client file does not.
	if t.creds.secrets != nil {
		own, err := sdk.TrustOf(t.secrets)
		if err != nil {
			return nil, err
		}
		trust.NodeIssuers, trust.Cluster = own.NodeIssuers, own.Cluster
	}
	if path := t.creds.configPath; t.creds.config != nil {
		trust.Untrusted = func(err error, refused bool) error {
			if refused {
				return fmt.Errorf("the node does not accept this client file, %s; is it another cluster's, or from before a finished rotation of the cluster CA? Issue a new one with chalkctl client new --cluster %s (%w)", path, cmp.Or(t.creds.config.Cluster, "<cluster>"), err)
			}
			return fmt.Errorf("this client file's cluster CA does not verify the node's certificate, %s: is the file another cluster's or from before a finished rotation of the cluster CA, then issue a new one with chalkctl client new --cluster %s; or does the address reach another cluster's node? (%w)", path, cmp.Or(t.creds.config.Cluster, "<cluster>"), err)
		}
	}
	conn, err := sdk.Dial(t.addr, trust, t.creds.cert)
	if err != nil {
		return nil, err
	}
	return t.nodes.release.watch(conn, t.name), nil
}

// pinFlags are the flags for a node in maintenance mode. They verify its self-signed certificate
// and add bootstrap clients that chalkctl can present to it.
type pinFlags struct {
	fingerprint      string
	insecure         bool
	bootstrapClients []string
}

func (p *pinFlags) register(fs *pflag.FlagSet) {
	fs.StringVar(&p.fingerprint, "fingerprint", "", "SHA-256 fingerprint the node prints on its console in maintenance mode")
	fs.BoolVar(&p.insecure, "insecure", false, "accept any certificate and print the node's fingerprint")
	fs.StringArrayVar(&p.bootstrapClients, "bootstrap-client", nil, bootstrapClientUsage)
}

func (p pinFlags) set() bool { return p.fingerprint != "" || p.insecure }

// validate requires exactly one of --fingerprint and --insecure.
func (p pinFlags) validate() error {
	if p.fingerprint != "" && p.insecure {
		return errors.New("pass either --fingerprint or --insecure")
	}
	if !p.set() {
		return errors.New("a node in maintenance mode is verified by its certificate's fingerprint; pass --fingerprint FP, or --insecure to accept any certificate")
	}
	return nil
}

// dialPinned connects to the node in maintenance mode at addr and offers it the client certificates
// in m. Messages refer to the node as node.
func (a *app) dialPinned(p pinFlags, addr, source, node string, m maintenanceClients) (*client.Conn, error) {
	if err := p.validate(); err != nil {
		return nil, err
	}
	return sdk.Dial(addr, a.trust(sdk.Trust{Fingerprint: p.fingerprint, Insecure: p.insecure, Source: source}, m, node), nil)
}

// clientsOf returns the client certificates chalkctl offers the node t in maintenance mode. These
// are the bootstrap clients of the node's Cluster and of p, followed by the certificate of its
// credentials.
func (a *app) clientsOf(t *target, p pinFlags) (maintenanceClients, error) {
	return a.maintenanceClients(t.cluster.Fleet(), t.cluster.docs, p.bootstrapClients, t.creds)
}

// nodePinFlags are the flags of a command that contacts an installed node or, with --fingerprint or
// --insecure, a node in maintenance mode.
type nodePinFlags struct {
	node nodeFlags
	pin  pinFlags
}

// dialEither connects to a node in maintenance mode if --fingerprint or --insecure is given.
// Otherwise it connects to an installed node.
func (a *app) dialEither(t *target, p pinFlags) (*client.Conn, error) {
	if p.set() {
		m, err := a.clientsOf(t, p)
		if err != nil {
			return nil, err
		}
		conn, err := a.dialPinned(p, t.addr, t.source, t.name, m)
		if err != nil {
			return nil, err
		}
		return t.nodes.release.watch(conn, t.name), nil
	}
	return dialInstalled(t)
}

// nodeAddressesUsage is the usage text of --address for commands that contact one or more nodes:
// config apply and upgrade.
const nodeAddressesUsage = "address of a node's chalkd as NODE=ADDR, or as ADDR alone when the command names one node, where ADDR is host or host:port; may be repeated (default each node's address in the cluster files)"

// namedAddressesUsage is the usage text of --address for rotate. rotate contacts every node, so a
// bare ADDR is not allowed.
const namedAddressesUsage = "address of a node's chalkd as NODE=ADDR, where ADDR is host or host:port; may be repeated (default each node's address in the cluster files)"

// namedAddresses is an --address flag that only accepts NODE=ADDR. Its type makes the help show
// that.
type namedAddresses struct{ *flavor.Addresses }

func (namedAddresses) Type() string { return "NODE=ADDR" }

// nodeSet reaches the nodes of a cluster with one set of credentials. Each node is reached at its
// address from --address, or else at the one in the cluster files.
type nodeSet struct {
	cluster   *cluster
	creds     *credentials
	addresses map[string]string
	// release warns about nodes that run a different release from chalkctl's.
	release *releaseCheck
}

// target returns the node called name, with its address from --address or else from the cluster
// files.
func (s nodeSet) target(name string) (*target, error) {
	if err := s.cluster.Node(name); err != nil {
		return nil, err
	}
	addr, source, err := s.cluster.address(s.addresses[name], name)
	if err != nil {
		return nil, err
	}
	t := &target{cluster: s.cluster, name: name, creds: s.creds, addr: addr, source: source, nodes: s}
	if s.creds.secrets != nil {
		if err := deliver.RequireSecretsOf(s.cluster.Cluster, *s.creds.secrets); err != nil {
			return nil, err
		}
		t.secrets = *s.creds.secrets
	}
	return t, nil
}

// Call runs fn on a connection to an installed node of the set.
func (s nodeSet) Call(_ context.Context, name string, fn func(conn *client.Conn) error) error {
	t, err := s.target(name)
	if err != nil {
		return err
	}
	return callNode(t, fn)
}

// callNode connects to an installed node, runs fn on the connection and closes it. It uses
// runsetup.Nodes, so errors contain the node's name.
func callNode(t *target, fn func(conn *client.Conn) error) error {
	return runsetup.Nodes{
		Dial:  func(context.Context, string) (*client.Conn, error) { return dialInstalled(t) },
		Hints: t.hints(),
	}.Call(context.Background(), t.name, fn)
}

// hints returns what client.Describe adds to errors of calls to t: the role of its credentials and
// chalkctl's release.
func (t *target) hints() client.Hints {
	h := client.Hints{Client: "chalkctl", Role: t.creds.role(), Credentials: "the secrets file"}
	if t.creds.secrets == nil && t.creds.config != nil {
		h.Credentials = "the client file " + t.creds.configPath
	}
	if r := t.nodes.release; r != nil && knownRelease(r.ours) {
		h.Release = r.ours
	}
	return h
}

// setup returns the run setup for the cluster of s, without output. It has what the renewer and the
// catch-up of the nodes' trust need.
func (s nodeSet) setup() *runsetup.Setup {
	st := &runsetup.Setup{Nodes: s, Cluster: s.cluster.Cluster}
	if s.creds != nil && s.creds.secrets != nil {
		st.Secrets, st.SecretsName = s.creds.secrets, s.creds.secretsName
	}
	return st
}

// nodeStatus reads an installed node's status.
func nodeStatus(ctx context.Context, t *target) (*nodev1.StatusResponse, error) {
	var st *nodev1.StatusResponse
	err := callNode(t, sdkflavor.Fetch(&st, func(conn *client.Conn) (*nodev1.StatusResponse, error) {
		return conn.Status(ctx, &nodev1.StatusRequest{})
	}))
	return st, err
}

// ViaFirst calls fn on the given nodes in order until one answers. It moves on to the next node if
// next accepts the error. It returns the name of the node that answered. An error contains the name
// of the node it came from.
func (s nodeSet) ViaFirst(ctx context.Context, names []string, next func(error) bool, fn func(conn *client.Conn) error) (string, error) {
	return sdkflavor.ViaFirst(ctx, s.Call, names, next, fn)
}

// names returns the cluster's nodes from the cluster files, or from --address if there are none.
func (s nodeSet) names() []string {
	if s.cluster.Partial() {
		return slices.Sorted(maps.Keys(s.addresses))
	}
	return s.cluster.NodeNames()
}

// soleNode returns the node that a bare --address ADDR applies to. That is the only name in names,
// or "" if there are several.
func soleNode(names []string) string {
	if len(names) == 1 {
		return names[0]
	}
	return ""
}

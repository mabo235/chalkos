// Package rotationtest serves fake chalkd nodes for tests of rotations. The nodes trust and serve
// what is delivered to them, report it in their status, and answer a flavor's hooks from scripts.
// The tests of the rotation driver, of chalkctl rotate and of orchestration use it.
//
// Spec.Flavor can add another flavor's own API and its part of the status. The package itself does
// not depend on any particular flavor.
package rotationtest

import (
	"context"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"

	hookv1 "github.com/chalkos-dev/chalkos/pkg/api/hook/v1"
	"github.com/chalkos-dev/chalkos/pkg/api/hook/v1/hookv1connect"
	nodev1 "github.com/chalkos-dev/chalkos/pkg/api/node/v1"
	"github.com/chalkos-dev/chalkos/pkg/api/node/v1/nodev1connect"
	"github.com/chalkos-dev/chalkos/pkg/chalkd"
	"github.com/chalkos-dev/chalkos/pkg/client"
	"github.com/chalkos-dev/chalkos/pkg/clustersecrets"
	"github.com/chalkos-dev/chalkos/pkg/installstate"
	"github.com/chalkos-dev/chalkos/pkg/materials"
	"github.com/chalkos-dev/chalkos/pkg/pki"
	"github.com/chalkos-dev/chalkos/pkg/sdk"
	"github.com/chalkos-dev/chalkos/pkg/sdk/rotation"
	"github.com/chalkos-dev/chalkos/pkg/sdk/sdktest"
	"github.com/chalkos-dev/chalkos/pkg/sdk/simnode"
)

// Spec describes a node of a Cluster. Flavor may be a fake that another package built for the node,
// or nil.
type Spec struct {
	Name   string
	Flavor Flavor
}

// Cluster is a set of fake nodes that trust and serve what a rotation delivers and report it in
// their status. Its fields control what the nodes answer. A test that changes a field while a
// rotation runs must hold Mu.
type Cluster struct {
	T     *testing.T
	Nodes map[string]*Node
	// Addrs are the nodes' addresses, host:port.
	Addrs map[string]string

	Mu sync.Mutex
	// Failing, when set, makes a node refuse calls as unavailable while it returns true for the
	// node.
	Failing func(node string) bool
	// Closed lists, by node, the connections that the node says it closed on UpdateTrust. The
	// format is chalkd's: "cp2 (2 connections)".
	Closed map[string][]string
	// Flavor is the flavor of the nodes' hooks. A DENIED reason without a domain gets this one.
	// Writes are the hooks that write. As in chalkd, a node keeps the final answer of a write by
	// run and step, and gives it again when the same step is called again.
	Flavor string
	Writes map[string]bool

	events []string
	hold   struct {
		what, node string
		polls      int
	}
}

// Record adds event to the events that TakeEvents returns.
func (c *Cluster) Record(event string) {
	c.Mu.Lock()
	defer c.Mu.Unlock()
	c.events = append(c.events, event)
}

// HoldFor makes Held return true for what on the node for the next polls.
func (c *Cluster) HoldFor(what, node string, polls int) {
	c.Mu.Lock()
	defer c.Mu.Unlock()
	c.hold.what, c.hold.node, c.hold.polls = what, node, polls
}

// Held reports whether the node should still report what, and counts the poll. The last poll
// records an event that the hold cleared. A Flavor can use it for its own states, such as a member
// that is not yet healthy.
func (c *Cluster) Held(what, node string) bool {
	c.Mu.Lock()
	defer c.Mu.Unlock()
	h := &c.hold
	if h.what != what || h.polls == 0 || node != "" && h.node != node {
		return false
	}
	if h.polls--; h.polls == 0 {
		c.events = append(c.events, what+" cleared")
	}
	return true
}

// TakeEvents returns the events recorded since the last TakeEvents.
func (c *Cluster) TakeEvents() []string {
	c.Mu.Lock()
	defer c.Mu.Unlock()
	events := c.events
	c.events = nil
	return events
}

// Flavor is another flavor's fake for a Node, set in a Spec. The node's RPCs call it for the
// flavor's part, as chalkd calls its flavors.
type Flavor interface {
	// FlavorName is the flavor that Info reports.
	FlavorName() string
	// Register adds the flavor's own API next to the node API, as a flavor in chalkd does.
	Register(server *connect.Server)
	// ApplyFlavor applies the node's materials (ApplyConfigRequest.materials).
	ApplyFlavor(ms *nodev1.Materials) error
	// AddStatus adds the flavor's own trust and certificates to a node's status.
	AddStatus(st *nodev1.StatusResponse)
}

// Node is a fake chalkd node. Down makes it refuse every call as unavailable.
type Node struct {
	nodev1connect.UnimplementedNodeServiceHandler
	c    *Cluster
	Name string
	// Cluster is the name of the node's cluster in the secrets.
	Cluster string
	Cert    *chalkd.NodeCertificate
	// Materials are the materials of the last delivery. The status reports them as chalkd does. Mu
	// guards them.
	Materials *nodev1.Materials
	// Pending are the units that the node reports as not yet running with their granted materials.
	// A delivery of materials restarts them. Those in Stuck stay pending, like units that fail to
	// start. Mu guards both.
	Pending, Stuck []string

	Mu   sync.Mutex
	Down bool
	// fence is the token the node accepted last, nil before the first. delivered is the token of
	// the last ApplyConfig, or "" if it had none. Mu guards both.
	fence     *nodev1.Fence
	delivered string

	// Flavor is another flavor's fake for this node, or nil.
	Flavor Flavor
	// TrustErr, when set, makes UpdateTrust fail with this error, like a node that answers but
	// refuses the bundle. Mu guards it.
	TrustErr error
	// Script lists the answers of each hook on the node, in order, in the format of
	// simnode.ParseAnswer. The last answer repeats. A hook without a script answers OK. Mu guards
	// it.
	Script map[string][]string
	// HookFacts are the facts of a hook's OK answer on the node, by hook. Mu guards them.
	HookFacts map[string]map[string]any

	answered map[string]int
	results  map[[2]string]*hookv1.RunResponse
	mux      http.Handler
}

// Run answers a hook from the node's script. It records the event "hook <hook> on <node>[ for
// <target>][ with <args as JSON>]: <answer>". For the kept answer of a write, the event ends in ":
// replayed".
func (n *Node) Run(_ context.Context, req *hookv1.RunRequest) (*hookv1.RunResponse, error) {
	if err := n.Refuse(); err != nil {
		return nil, err
	}
	call := "hook " + req.Hook + " on " + n.Name
	if req.Target != "" {
		call += " for " + req.Target
	}
	if len(req.Args.GetFields()) > 0 {
		data, _ := json.Marshal(req.Args.AsMap())
		call += " with " + string(data)
	}
	n.Mu.Lock()
	defer n.Mu.Unlock()
	key := [2]string{req.Run, req.Step}
	if recorded, ok := n.results[key]; ok {
		n.c.Record(call + ": replayed")
		resp := proto.Clone(recorded).(*hookv1.RunResponse)
		resp.Replayed = true
		return resp, nil
	}
	answer := "OK"
	if script := n.Script[req.Hook]; len(script) > 0 {
		answer = script[min(n.answered[req.Hook], len(script)-1)]
	}
	n.answered[req.Hook]++
	n.c.Record(call + ": " + answer)
	resp, err := simnode.ParseAnswer(answer, n.c.Flavor)
	if err != nil {
		return nil, err
	}
	if f, ok := n.HookFacts[req.Hook]; ok && resp.Result == hookv1.RunResponse_RESULT_OK {
		if resp.Facts, err = structpb.NewStruct(f); err != nil {
			return nil, err
		}
	}
	if n.c.Writes[req.Hook] && resp.Result != hookv1.RunResponse_RESULT_RETRY {
		n.results[key] = resp
	}
	return resp, nil
}

// Call runs fn on an in-process connection to the node n, without TLS. It has the signature of
// Driver.Call. A Driver that uses it can run in a synctest bubble. A node that is Down refuses
// every call.
func (c *Cluster) Call(_ context.Context, _ clustersecrets.Secrets, n rotation.Node, fn func(conn *client.Conn) error) error {
	node, ok := c.Nodes[n.Name]
	if !ok {
		return fmt.Errorf("no node %s", n.Name)
	}
	return fn(client.InProcess(node.mux))
}

// Refuse returns the error of a call that the node refuses as unavailable, because it is Down or
// the Cluster's Failing says so. A Flavor calls it before it answers a call of its own.
func (n *Node) Refuse() error {
	n.Mu.Lock()
	down := n.Down
	n.Mu.Unlock()
	if down || (n.c.Failing != nil && n.c.Failing(n.Name)) {
		return connect.NewError(connect.CodeUnavailable, "the node is down")
	}
	return nil
}

// Info reports the node's name, which sdk.DialInstalled checks, and the node's Flavor if it has
// one.
func (n *Node) Info(ctx context.Context, _ *nodev1.InfoRequest) (*nodev1.InfoResponse, error) {
	if err := n.Refuse(); err != nil {
		return nil, err
	}
	resp := &nodev1.InfoResponse{Mode: nodev1.Mode_MODE_NORMAL, NodeName: n.Name}
	if n.Flavor != nil {
		resp.Flavor = n.Flavor.FlavorName()
	}
	return resp, nil
}

func (n *Node) ApplyConfig(ctx context.Context, req *nodev1.ApplyConfigRequest) (*nodev1.ApplyConfigResponse, error) {
	if err := n.Refuse(); err != nil {
		return nil, err
	}
	if info, ok := connect.CallInfoForServerContext(ctx); ok {
		n.Mu.Lock()
		n.delivered = info.RequestHeader().Get(client.FenceHeader)
		n.Mu.Unlock()
	}
	switch {
	case req.Trust != nil:
		n.c.Record(n.Name + " trust")
		n.Mu.Lock()
		err := n.Cert.ReplaceTrust(req.Trust)
		n.Mu.Unlock()
		if err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, err.Error()).WithCause(err)
		}
	case len(req.NodeCertificate) > 0:
		n.c.Record(n.Name + " node certificate")
		n.Mu.Lock()
		err := n.Cert.Replace(string(req.NodeCertificate), string(req.NodeKey), time.Now())
		n.Mu.Unlock()
		if err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, err.Error()).WithCause(err)
		}
	case req.Materials != nil:
		n.c.Record(n.Name + " materials")
		n.Mu.Lock()
		n.Materials, n.Pending = req.Materials, slices.Clone(n.Stuck)
		n.Mu.Unlock()
		if n.Flavor != nil {
			if err := n.Flavor.ApplyFlavor(req.Materials); err != nil {
				return nil, connect.NewError(connect.CodeInvalidArgument, err.Error()).WithCause(err)
			}
		}
	}
	return &nodev1.ApplyConfigResponse{}, nil
}

func (n *Node) Status(ctx context.Context, _ *nodev1.StatusRequest) (*nodev1.StatusResponse, error) {
	if err := n.Refuse(); err != nil {
		return nil, err
	}
	n.Mu.Lock()
	clusterCAs, _ := pki.Fingerprints(n.Cert.ClusterCA())
	nodeIssuers, _ := pki.Fingerprints(string(n.Cert.Trust().NodeIssuer))
	st := &nodev1.StatusResponse{Trust: []*nodev1.TrustStatus{{Name: "cluster CA", Fingerprints: clusterCAs}, {Name: "node issuer", Fingerprints: nodeIssuers}}, Fence: n.fence, TrustState: n.Cert.TrustState()}
	chain := n.Cert.Current().TLS.Certificate
	nodeIssuer, _ := x509.ParseCertificate(chain[1])
	st.Certificates = append(st.Certificates, &nodev1.CertificateStatus{Name: "node", Issuer: pki.Fingerprint(nodeIssuer.Raw)})
	if ms := n.Materials; ms != nil {
		index, err := materials.IndexOf(ms)
		if err != nil {
			n.Mu.Unlock()
			return nil, err
		}
		st.Materials = index.Status()
		for _, m := range ms.Materials {
			// chalkd reports the certificate of each CA material as "material <name>".
			if cert, err := pki.FirstCertificate(m.Current); m.Type == string(materials.X509CA) && err == nil {
				st.Certificates = append(st.Certificates, &nodev1.CertificateStatus{Name: "material " + m.Name, Fingerprint: pki.Fingerprint(cert.Raw)})
			}
		}
		st.Materials.PendingUnits = slices.Clone(n.Pending)
	}
	n.Mu.Unlock()
	if n.Flavor != nil {
		n.Flavor.AddStatus(st)
	}
	return st, nil
}

// Fence accepts every token, like a node that no other executor fenced, and keeps it for Status to
// report.
func (n *Node) Fence(ctx context.Context, _ *nodev1.FenceRequest) (*nodev1.FenceResponse, error) {
	if err := n.Refuse(); err != nil {
		return nil, err
	}
	info, _ := connect.CallInfoForServerContext(ctx)
	f, err := client.ParseFence(info.RequestHeader().Get(client.FenceHeader))
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err.Error())
	}
	n.Mu.Lock()
	defer n.Mu.Unlock()
	n.fence = &nodev1.Fence{Cluster: f.Cluster, Generation: f.Generation, Executor: info.RequestHeader().Get(client.ExecutorHeader)}
	return &nodev1.FenceResponse{Fence: n.fence}, nil
}

// DeliveredFence returns the fencing token of the node's last ApplyConfig, or "" if it had none.
func (n *Node) DeliveredFence() string {
	n.Mu.Lock()
	defer n.Mu.Unlock()
	return n.delivered
}

// UpdateTrust applies the trust bundle as chalkd does: it keeps the newer lists and the higher
// generation. It answers with what the node then holds, and with the Cluster's Closed entry for the
// node.
func (n *Node) UpdateTrust(_ context.Context, req *nodev1.UpdateTrustRequest) (*nodev1.UpdateTrustResponse, error) {
	if err := n.Refuse(); err != nil {
		return nil, err
	}
	n.c.Record(n.Name + " update trust")
	n.Mu.Lock()
	defer n.Mu.Unlock()
	if n.TrustErr != nil {
		return nil, n.TrustErr
	}
	if err := n.Cert.ReplaceTrust(req.Trust); err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err.Error()).WithCause(err)
	}
	n.c.Mu.Lock()
	closed := n.c.Closed[n.Name]
	n.c.Mu.Unlock()
	return &nodev1.UpdateTrustResponse{State: n.Cert.TrustState(), Closed: closed}, nil
}

// ServesNodeIssuer reports whether the node serves a certificate of the node issuer with this
// fingerprint.
func (n *Node) ServesNodeIssuer(nodeIssuer string) bool {
	return pki.Fingerprint(n.Cert.Current().TLS.Certificate[1]) == nodeIssuer
}

// Fingerprint returns the SHA-256 fingerprint of the PEM certificate.
func Fingerprint(t *testing.T, certificate string) string {
	t.Helper()
	cert, err := pki.ParseCertificate([]byte(certificate))
	if err != nil {
		t.Fatal(err)
	}
	return pki.Fingerprint(cert.Raw)
}

// New serves the nodes with certificates from the node issuer in s. The nodes trust the cluster CA
// in s and belong to its cluster. New also registers the Flavor of each Spec that has one.
func New(t *testing.T, s clustersecrets.Secrets, nodes []Spec) *Cluster {
	t.Helper()
	return newCluster(t, s, nodes, true)
}

// NewInProcess is like New, but serves the nodes without sockets. The Driver must use the Cluster's
// Call. Tests that run in a synctest bubble need this. Addrs is empty.
func NewInProcess(t *testing.T, s clustersecrets.Secrets, nodes []Spec) *Cluster {
	t.Helper()
	return newCluster(t, s, nodes, false)
}

func newCluster(t *testing.T, s clustersecrets.Secrets, nodes []Spec, serve bool) *Cluster {
	t.Helper()
	c := &Cluster{T: t, Nodes: map[string]*Node{}, Addrs: map[string]string{}}
	cluster := s.Cluster
	for _, spec := range nodes {
		nodeIssuer := s.NodeIssuer.Current.CertKey()
		trust, err := sdk.TrustBundleOf(s)
		if err != nil {
			t.Fatal(err)
		}
		trustFile, err := installstate.TrustJSON(trust)
		if err != nil {
			t.Fatal(err)
		}
		n := &Node{c: c, Name: spec.Name, Cluster: cluster, Flavor: spec.Flavor, answered: map[string]int{}, results: map[[2]string]*hookv1.RunResponse{}}
		dir := filepath.Join(t.TempDir(), "chalkd")
		cert, err := pki.IssueNode(nodeIssuer, pki.NodeNames{CommonName: spec.Name, DNSNames: []string{spec.Name}}, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		writeFile(t, filepath.Join(dir, installstate.NodeCertificateFile), cert.Certificate+cert.Key)
		writeFile(t, filepath.Join(dir, installstate.CAFile), s.CA.Current.Certificate)
		writeFile(t, filepath.Join(dir, installstate.TrustFile), string(trustFile))
		if n.Cert, err = chalkd.LoadNodeCertificate(dir); err != nil {
			t.Fatal(err)
		}
		mux := http.NewServeMux()
		server := connect.NewServer()
		nodev1connect.RegisterNodeServiceHandler(server, n)
		hookv1connect.RegisterHookServiceHandler(server, n)
		if n.Flavor != nil {
			n.Flavor.Register(server)
		}
		connecthttp.Mount(mux, server)
		n.mux = mux
		if serve {
			c.Addrs[spec.Name] = sdktest.ServeTLS(t, mux, chalkd.TLSConfig(n.Cert.GetCertificate, n.Cert.ClientCAs))
		}
		c.Nodes[spec.Name] = n
	}
	return c
}

// writeFile writes content to the file at path, creating its directory.
func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

// RotationNodes returns the named nodes in the form a rotation's caller passes them, in the given
// order. They have their addresses but no documents.
func (c *Cluster) RotationNodes(names ...string) []rotation.Node {
	nodes := make([]rotation.Node, len(names))
	for i, name := range names {
		nodes[i] = rotation.Node{Name: name, Address: c.Addrs[name]}
	}
	return nodes
}

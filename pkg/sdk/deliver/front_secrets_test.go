package deliver_test

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	"google.golang.org/protobuf/types/known/timestamppb"

	nodev1 "github.com/chalkos-dev/chalkos/pkg/api/node/v1"
	"github.com/chalkos-dev/chalkos/pkg/api/node/v1/nodev1connect"
	"github.com/chalkos-dev/chalkos/pkg/client"
	"github.com/chalkos-dev/chalkos/pkg/clustersecrets"
	"github.com/chalkos-dev/chalkos/pkg/clustersecrets/secretstest"
	imagecontract "github.com/chalkos-dev/chalkos/pkg/contract"
	"github.com/chalkos-dev/chalkos/pkg/materials"
	"github.com/chalkos-dev/chalkos/pkg/pki"
	"github.com/chalkos-dev/chalkos/pkg/schema/schematest"
	"github.com/chalkos-dev/chalkos/pkg/sdk"
	"github.com/chalkos-dev/chalkos/pkg/sdk/deliver"
	"github.com/chalkos-dev/chalkos/pkg/sdk/deliver/delivertest"
	"github.com/chalkos-dev/chalkos/pkg/sdk/sdktest"
	"github.com/chalkos-dev/chalkos/pkg/storage"
)

// installedNode is a node in normal mode that runs the image test-metal, without config, volumes or
// materials. It answers the calls that Front.Prepare makes before a delivery.
type installedNode struct {
	nodev1connect.UnimplementedNodeServiceHandler
	name    string
	schemas map[string][]byte
	secrets []byte
	// materials are the materials the node reports.
	materials *nodev1.MaterialsStatus
}

func (n *installedNode) Info(context.Context, *nodev1.InfoRequest) (*nodev1.InfoResponse, error) {
	return &nodev1.InfoResponse{Mode: nodev1.Mode_MODE_NORMAL, NodeName: n.name}, nil
}

func (n *installedNode) Contract(context.Context, *nodev1.ContractRequest) (*nodev1.ContractResponse, error) {
	return &nodev1.ContractResponse{Schemas: n.schemas, Image: "test-metal", Platform: "metal", Secrets: n.secrets}, nil
}

func (n *installedNode) Status(context.Context, *nodev1.StatusRequest) (*nodev1.StatusResponse, error) {
	return &nodev1.StatusResponse{Boot: &nodev1.BootStatus{Running: &nodev1.BootImage{RootHash: []byte{0xab}}}, Materials: n.materials}, nil
}

func (n *installedNode) GetConfig(context.Context, *nodev1.GetConfigRequest) (*nodev1.GetConfigResponse, error) {
	return nil, connect.NewError(connect.CodeNotFound, "no config")
}

// secretsLab returns the cluster lab with n1 and n2, its secrets, a connection to each node, and
// the nodes. The image declares the materials of secretstest.Declarations, with a changed lifetime
// for the CA ca. The nodes enroll a recovery key on a new encrypted volume. They are served over
// TLS with node certificates issued an hour ago.
func secretsLab(t *testing.T) (*deliver.Cluster, *clustersecrets.Secrets, map[string]*client.Conn, map[string]*installedNode) {
	t.Helper()
	path := delivertest.Lab(t, "n1", "n2")
	dir := filepath.Dir(path)
	d := secretstest.Declarations()
	ca := d.Materials["ca"]
	ca.Lifetime = "20y"
	d.Materials["ca"] = ca
	declared, err := json.Marshal(d)
	if err != nil {
		t.Fatal(err)
	}
	delivertest.WriteFile(t, filepath.Join(dir, "images", "test-metal", imagecontract.SecretsFile), string(declared))
	for i, n := range []string{"n1", "n2"} {
		delivertest.WriteFile(t, filepath.Join(dir, "nodes", n+".yaml"),
			strings.Replace(delivertest.SystemDisk, "spec: {disk: {serial: chalk-target}}", "spec: {disk: {serial: chalk-target}, encryption: {fallback: recovery-key}}", 1)+
				"---\n"+delivertest.Network(fmt.Sprintf("10.0.0.%d", 11+i))+
				"---\napiVersion: storage.chalkos.dev/v1alpha1\nkind: Volume\nmetadata: {name: data}\nspec: {size: 1G, format: ext4, mountPoint: /srv/data, encryption: {mode: tpm2}}\n")
	}
	fc := delivertest.Load(t, path)
	c := deliver.NewCluster(fc, nil, nil)

	s := secretstest.Cluster(t, "lab", time.Now())
	schemas := map[string][]byte{}
	schemaDir := t.TempDir()
	schematest.Copy(t, schemaDir, sdktest.Schemas...)
	entries, err := os.ReadDir(schemaDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		data, err := os.ReadFile(filepath.Join(schemaDir, e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		schemas[e.Name()] = data
	}
	nodeIssuer := s.NodeIssuer.Current.CertKey()
	admin, err := sdk.AdminCertificate(s, "deliver-test", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	conns, nodes := map[string]*client.Conn{}, map[string]*installedNode{}
	for _, name := range []string{"n1", "n2"} {
		cert, err := pki.IssueNode(nodeIssuer, pki.NodeNames{CommonName: name, DNSNames: []string{name}}, time.Now().Add(-time.Hour))
		if err != nil {
			t.Fatal(err)
		}
		pair, err := tls.X509KeyPair([]byte(cert.Certificate), []byte(cert.Key))
		if err != nil {
			t.Fatal(err)
		}
		server := connect.NewServer()
		nodes[name] = &installedNode{name: name, schemas: schemas, secrets: declared}
		nodev1connect.RegisterNodeServiceHandler(server, nodes[name])
		mux := http.NewServeMux()
		connecthttp.Mount(mux, server)
		addr := sdktest.ServeTLS(t, mux, &tls.Config{Certificates: []tls.Certificate{pair}})
		conn, _, err := sdk.DialInstalled(t.Context(), addr, s, name, admin)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { conn.Close() })
		conns[name] = conn
	}
	return c, &s, conns, nodes
}

// warnedOnce is a WarnOnce that keeps each warning once, as chalkctl prints them, and counts the
// calls.
type warnedOnce struct {
	mu    sync.Mutex
	calls int
	kept  []string
}

func (w *warnedOnce) warn(warning string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.calls++
	for _, k := range w.kept {
		if k == warning {
			return
		}
	}
	w.kept = append(w.kept, warning)
}

// TestPrepareWithSecrets prepares deliveries to two nodes in parallel, with the cluster's secrets.
// It proves that each request carries the node's own materials and the fallback secret for its new
// encrypted volume. Both nodes pass the warning about changed generation parameters to WarnOnce,
// which keeps it once.
func TestPrepareWithSecrets(t *testing.T) {
	c, s, conns, _ := secretsLab(t)
	once := &warnedOnce{}
	var mu sync.Mutex
	var warned []string
	asked := map[string]string{}
	f := &deliver.Front{
		Cluster: c, Secrets: s,
		Output: deliver.Output{
			WarnOnce: once.warn,
			Warn: func(format string, args ...any) {
				mu.Lock()
				defer mu.Unlock()
				warned = append(warned, format)
			},
		},
		Fallback: func(_ context.Context, node, fallback string) (string, error) {
			mu.Lock()
			defer mu.Unlock()
			asked[node] = fallback
			return clustersecrets.RecoveryKey(s.RecoverySecret, node)
		},
	}
	prepared := map[string]*deliver.Prepared{}
	var wg sync.WaitGroup
	for name, conn := range conns {
		wg.Go(func() {
			p, err := f.Prepare(t.Context(), conn, name)
			if err != nil {
				t.Errorf("Prepare(%s) = %v", name, err)
				return
			}
			mu.Lock()
			defer mu.Unlock()
			prepared[name] = p
		})
	}
	wg.Wait()
	if t.Failed() {
		return
	}
	for name, p := range prepared {
		want, err := clustersecrets.RecoveryKey(s.RecoverySecret, name)
		if err != nil {
			t.Fatal(err)
		}
		if p.Request.Materials == nil || p.Request.FallbackSecret != want || asked[name] != storage.FallbackRecoveryKey {
			t.Errorf("%s: materials %v, fallback %q asked as %q", name, p.Request.Materials != nil, p.Request.FallbackSecret, asked[name])
		}
	}
	if once.calls != 2 || len(once.kept) != 1 || !strings.Contains(once.kept[0], "generation parameters changed") {
		t.Errorf("WarnOnce heard %d calls, kept %q", once.calls, once.kept)
	}
	if len(warned) != 0 {
		t.Errorf("Warn heard %q", warned)
	}
}

// TestPrepareRefusesARevokedNode proves that a node whose certificate was issued before its name's
// cutoff is refused, unless IgnoreRevoked is set. It also proves that a Front works without Output
// callbacks.
func TestPrepareRefusesARevokedNode(t *testing.T) {
	c, s, conns, _ := secretsLab(t)
	if _, err := s.Revoke("n1", "test", time.Now()); err != nil {
		t.Fatal(err)
	}
	f := &deliver.Front{Cluster: c, Secrets: s, Fallback: func(_ context.Context, node, _ string) (string, error) {
		return clustersecrets.RecoveryKey(s.RecoverySecret, node)
	}}
	_, err := f.Prepare(t.Context(), conns["n1"], "n1")
	if err == nil || !strings.HasPrefix(err.Error(), "n1 is revoked: its certificate was issued ") || !strings.HasSuffix(err.Error(), "; pass --ignore-revoked to reach it") {
		t.Errorf("Prepare of a revoked node = %v", err)
	}
	if _, err := f.Prepare(t.Context(), conns["n2"], "n2"); err != nil {
		t.Errorf("Prepare of n2 = %v", err)
	}
	f.Options.IgnoreRevoked = true
	if _, err := f.Prepare(t.Context(), conns["n1"], "n1"); err != nil {
		t.Errorf("Prepare with IgnoreRevoked = %v", err)
	}
}

// TestPrepareRenewsADueLeaf proves that a node with its materials gets them again only once a leaf
// is due, after two thirds of its lifetime. Prepare then sends the materials with a new leaf, and
// Refresh asks for them on a node that already runs the config. A delivery of only config still
// works.
func TestPrepareRenewsADueLeaf(t *testing.T) {
	c, s, conns, nodes := secretsLab(t)
	f := &deliver.Front{Cluster: c, Secrets: s, Fallback: func(_ context.Context, node, _ string) (string, error) {
		return clustersecrets.RecoveryKey(s.RecoverySecret, node)
	}}
	p, err := f.Prepare(t.Context(), conns["n1"], "n1")
	if err != nil {
		t.Fatal(err)
	}
	index, err := materials.IndexOf(p.Request.Materials)
	if err != nil {
		t.Fatal(err)
	}
	held := index.Status()
	var leaf *nodev1.MaterialDigest
	for _, m := range held.GetMaterials() {
		if m.GetType() == string(materials.Leaf) {
			leaf = m
		}
	}
	if leaf == nil {
		t.Fatalf("n1's cut %v holds no leaf", held)
	}
	nodes["n1"].materials = held
	if p, err = f.Prepare(t.Context(), conns["n1"], "n1"); err != nil {
		t.Fatal(err)
	}
	if p.Request.Materials != nil {
		t.Error("Prepare delivers materials to a node that holds a fresh leaf")
	}
	if refresh, err := f.Refresh(t.Context(), conns["n1"], "n1"); err != nil || refresh {
		t.Errorf("Refresh of a node that holds a fresh leaf = %v, %v", refresh, err)
	}

	// The node's leaf was issued 250 days ago and is valid for a year.
	issued := time.Now().Add(-250 * 24 * time.Hour)
	leaf.NotBefore, leaf.NotAfter = timestamppb.New(issued), timestamppb.New(issued.AddDate(1, 0, 0))
	if p, err = f.Prepare(t.Context(), conns["n1"], "n1"); err != nil {
		t.Fatal(err)
	}
	if p.Request.Materials == nil {
		t.Fatal("Prepare delivers no materials to a node that holds a due leaf")
	}
	renewed, err := materials.IndexOf(p.Request.Materials)
	if err != nil {
		t.Fatal(err)
	}
	if e := renewed.Materials[leaf.GetName()]; e.NotAfter == nil || !e.NotAfter.After(leaf.GetNotAfter().AsTime()) {
		t.Errorf("the delivered leaf expires %v, not after the held one's %v", e.NotAfter, leaf.GetNotAfter().AsTime())
	}
	if refresh, err := f.Refresh(t.Context(), conns["n1"], "n1"); err != nil || !refresh {
		t.Errorf("Refresh of a node that holds a due leaf = %v, %v", refresh, err)
	}
	// A delivery of only config still works. The due leaf waits for a delivery that sends
	// materials.
	for name, o := range map[string]deliver.Options{
		"a trial":            {Try: time.Minute},
		"an ordered trial":   {Try: time.Minute, Ordered: true},
		"--ignore-readiness": {IgnoreReadiness: true},
	} {
		g := *f
		g.Options = o
		if p, err := g.Prepare(t.Context(), conns["n1"], "n1"); err != nil || p.Request.Materials != nil {
			t.Errorf("%s to a node that holds a due leaf: %v", name, err)
		}
	}
}

package chalkctl

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	nodev1 "github.com/chalkos-dev/chalkos/pkg/api/node/v1"
	"github.com/chalkos-dev/chalkos/pkg/chalkctl/contexts"
	"github.com/chalkos-dev/chalkos/pkg/chalkctl/flavor"
	"github.com/chalkos-dev/chalkos/pkg/clustersecrets"
	"github.com/chalkos-dev/chalkos/pkg/clustersecrets/secretstest"
	"github.com/chalkos-dev/chalkos/pkg/install"
	"github.com/chalkos-dev/chalkos/pkg/materials"
	"github.com/chalkos-dev/chalkos/pkg/pki"
	"github.com/chalkos-dev/chalkos/pkg/schema/schematest"
	"github.com/chalkos-dev/chalkos/pkg/sdk/sdktest"
)

// testFleetYAML contains the cluster files of the test cluster lab. Its node n1 is at 10.0.0.11,
// uses cluster.yaml and nodes/n1.yaml, and runs the image test-metal from the directory
// images/test-metal. The nodes of the pool lab come last, so a test can add a node by appending a
// line.
const testFleetYAML = `apiVersion: fleet.chalkos.dev/v1alpha1
kind: Cluster
metadata: {name: lab}
spec:
  images:
    test-metal: {source: {directory: images/test-metal}}
  files: [cluster.yaml]
---
apiVersion: fleet.chalkos.dev/v1alpha1
kind: MachinePool
metadata: {name: lab}
spec:
  clusterRef: {name: lab}
  imageName: test-metal
  machines:
    n1: {address: 10.0.0.11, files: [nodes/n1.yaml]}
`

// flavorCluster sets the flavor of the Cluster lab in the cluster files at path, which have the
// form of testFleetYAML.
func flavorCluster(t *testing.T, path, flavor string) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	const plain = "kind: Cluster\nmetadata: {name: lab}\nspec:\n"
	if strings.Contains(string(data), plain+"  flavor: "+flavor+"\n") {
		return
	}
	if !strings.Contains(string(data), plain) {
		t.Fatalf("%s holds no Cluster lab of testFleetYAML", path)
	}
	writeFile(t, path, strings.Replace(string(data), plain, plain+"  flavor: "+flavor+"\n", 1))
}

// labImages matches the images of the Cluster lab in the form written by testFleetYAML and
// writeNodes.
var labImages = regexp.MustCompile(`kind: Cluster\nmetadata: \{name: lab\}\nspec:\n(?:  flavor: .*\n)?(  images:\n(?:    .*\n)+)`)

// otherCluster returns a further YAML document, starting with ---, for a Cluster with the given
// name. It has the images of the Cluster lab in docs. fields are the other lines of its spec,
// indented by two spaces.
func otherCluster(t *testing.T, docs, name, fields string) string {
	t.Helper()
	m := labImages.FindStringSubmatch(docs)
	if m == nil {
		t.Fatalf("the cluster files hold no Cluster lab with images:\n%s", docs)
	}
	return "---\napiVersion: fleet.chalkos.dev/v1alpha1\nkind: Cluster\nmetadata: {name: " + name + "}\nspec:\n" + fields + m[1]
}

// loadAt loads the cluster in the cluster files at path, like a command with --file path.
func (a *app) loadAt(ctx context.Context, path string) (*cluster, error) {
	return a.loadCluster(ctx, flavor.ClusterFlags{File: path})
}

// testClusterYAML contains the documents the cluster's nodes share: the Endpoint of
// testEndpointYAML.
const testClusterYAML = testEndpointYAML

// testEndpointYAML is the Endpoint api at 10.0.0.10 with the ports apiserver and chalkd.
const testEndpointYAML = `apiVersion: chalkos.dev/v1alpha1
kind: Endpoint
metadata: {name: api}
spec: {addresses: [10.0.0.10], ports: [{name: apiserver, port: 6443}, {name: chalkd, port: 50000}]}
`

// n1's documents: its system disk with the serial chalk-target, and its static address.
const (
	n1SystemDisk = "apiVersion: storage.chalkos.dev/v1alpha1\nkind: SystemDisk\nmetadata: {name: system}\nspec: {disk: {serial: chalk-target}}\n"
	n1Network    = "apiVersion: networkd.chalkos.dev/v1alpha1\nkind: Network\nmetadata: {name: 10-uplink}\nspec: {network: {address: [10.0.0.11/24]}}\n"
)

// n1TimeSync makes n1 also use the time servers from DHCP. The effect chrony-dhcp restarts a unit
// for this change.
const n1TimeSync = "apiVersion: time.chalkos.dev/v1alpha1\nkind: TimeSync\nmetadata: {name: default}\nspec: {dhcp: true}\n"

// testRootHash is the root hash in the metadata.json of the test image directory.
var testRootHash = strings.Repeat("ab", 32)

// writeFleet writes the test cluster's cluster files to dir and returns their path. n1 gets the
// given documents, or else n1SystemDisk and n1Network.
func writeFleet(t *testing.T, dir string, docs ...string) string {
	t.Helper()
	if len(docs) == 0 {
		docs = []string{n1SystemDisk, n1Network}
	}
	writeFile(t, filepath.Join(dir, "chalkos.yaml"), testFleetYAML)
	writeFile(t, filepath.Join(dir, "cluster.yaml"), testClusterYAML)
	writeFile(t, filepath.Join(dir, "nodes", "n1.yaml"), strings.Join(docs, "---\n"))
	writeImageDir(t, filepath.Join(dir, "images", "test-metal"), "test-metal", "metal", testRootHash, false)
	return filepath.Join(dir, "chalkos.yaml")
}

// writeImageDir writes the files chalkctl reads from an image directory, except the image itself: a
// metadata.json with the name, platform and root hash, and the fixture schemas. With flavored, it
// adds the chalktest flavor and the materials of secretstest.Declarations.
func writeImageDir(t *testing.T, dir, name, platform, rootHash string, flavored bool) {
	t.Helper()
	flavor := ""
	if flavored {
		declared, err := json.Marshal(secretstest.Declarations())
		if err != nil {
			t.Fatal(err)
		}
		writeFile(t, filepath.Join(dir, materials.File), string(declared))
		flavor = secretstest.Flavor
	}
	writeFile(t, filepath.Join(dir, "metadata.json"), fmt.Sprintf(`{"schemaVersion": 0, "id": "chalkos", "name": %q, "platform": %q, "flavor": %q, "rootHash": %q, "kinds": []}`, name, platform, flavor, rootHash))
	schematest.Copy(t, filepath.Join(dir, "schemas"), sdktest.Schemas...)
}

// TestValidate checks each node's config against the schemas in its image's directory. This needs
// neither a secrets file nor a node. The error lists every node with invalid config.
func TestValidate(t *testing.T) {
	ta := newTestApp(t)
	ta.withoutSecrets(t)
	path := writeFleet(t, ta.dir)
	if err := ta.run(context.Background(), []string{"validate", "--file", path}); err != nil {
		t.Fatal(err)
	}
	if want := "n1: valid for the image test-metal (test-metal on metal, root hash abababababab), config "; !strings.Contains(ta.stdout.String(), want) {
		t.Errorf("stdout = %q, want %q", ta.stdout, want)
	}
	// n2's Network has a misspelled key.
	writeFile(t, path, testFleetYAML+"    n2: {address: 10.0.0.12, files: [nodes/n2.yaml]}\n")
	writeFile(t, filepath.Join(ta.dir, "nodes", "n2.yaml"), strings.Join([]string{
		n1SystemDisk,
		"apiVersion: networkd.chalkos.dev/v1alpha1\nkind: Network\nmetadata: {name: 10-uplink}\nspec: {network: {gatway: 10.0.0.1}}\n",
	}, "---\n"))
	ta.stdout.Reset()
	err := ta.run(context.Background(), []string{"validate", "--file", path})
	if err == nil || !strings.Contains(err.Error(), "the config of 1 node is invalid") || !strings.Contains(err.Error(), "\nnode n2: ") || !strings.Contains(err.Error(), "gatway") {
		t.Errorf("validate = %v, want n2's misspelled key named", err)
	}
	if !strings.Contains(ta.stdout.String(), "n1: valid") {
		t.Errorf("stdout = %q, want n1 valid all the same", ta.stdout)
	}
	// -o json prints the result of each node and fails in the same way.
	ta.stdout.Reset()
	if err := ta.run(context.Background(), []string{"validate", "--file", path, "-o", "json"}); err == nil {
		t.Error("validate -o json of an invalid config passed")
	}
	var v validation
	if err := json.Unmarshal(ta.stdout.Bytes(), &v); err != nil {
		t.Fatalf("%v:\n%s", err, ta.stdout)
	}
	if n := v.Nodes; len(n) != 2 || n[0].Node != "n1" || !n[0].Valid || n[0].Report == nil || n[0].Preflight != "chalkctl config apply n1 --cluster lab --dry-run" || n[0].Image != "test-metal" || n[0].RootHash != testRootHash || len(n[0].ConfigVersion) == 0 ||
		n[1].Node != "n2" || n[1].Valid || !strings.Contains(n[1].Error, "gatway") {
		t.Errorf("validate -o json =\n%s", ta.stdout)
	}
	ta.stdout.Reset()
	if err := ta.run(context.Background(), []string{"validate", "n1", "n1", "--file", path}); err != nil || strings.Count(ta.stdout.String(), "n1: valid") != 1 {
		t.Errorf("validate n1 twice: %v, %q, want n1 checked once", err, ta.stdout)
	}
	// An unknown node is a usage error and stops the command before it checks any node.
	ta.stdout.Reset()
	if got := ta.execute(context.Background(), "validate", "n1", "n9", "--file", path); got != 2 || strings.Contains(ta.stdout.String(), "n1: valid") || !strings.Contains(ta.stderr.String(), "has no node n9") {
		t.Errorf("validate n1 n9 exits with %d, stdout %q, stderr %q", got, ta.stdout, ta.stderr)
	}
}

// TestValidateUnparsableNodeFile proves that one node's unparsable file does not hide the results
// of the others. The flavors' check of the cluster files skips that node. validate reports the
// error for the node, still checks the other one, and exits with an error.
func TestValidateUnparsableNodeFile(t *testing.T) {
	ta := newTestApp(t)
	ta.withoutSecrets(t)
	path := writeFleet(t, ta.dir)
	writeFile(t, path, testFleetYAML+"    n2: {address: 10.0.0.12, files: [nodes/n2.yaml]}\n")
	writeFile(t, filepath.Join(ta.dir, "nodes", "n2.yaml"), "kind: [\n")
	if got := ta.execute(context.Background(), "validate", "--file", path); got != 1 {
		t.Errorf("validate exits with %d, want 1", got)
	}
	if want := "the config of 1 node is invalid:\nnode n2: nodes/n2.yaml: "; !strings.Contains(ta.stderr.String(), want) {
		t.Errorf("stderr = %q, want %q", ta.stderr, want)
	}
	if !strings.Contains(ta.stdout.String(), "n1: valid") {
		t.Errorf("stdout = %q, want n1 valid all the same", ta.stdout)
	}
}

// TestValidateNamesASharedErrorOnce proves that an error in a file several nodes share is printed
// once, with the names of those nodes.
func TestValidateNamesASharedErrorOnce(t *testing.T) {
	ta := newTestApp(t)
	ta.withoutSecrets(t)
	path := writeFleet(t, ta.dir)
	writeFile(t, path, testFleetYAML+"    n2: {address: 10.0.0.12, files: [nodes/n1.yaml]}\n")
	writeFile(t, filepath.Join(ta.dir, "cluster.yaml"), "kind: [\n")
	err := ta.run(context.Background(), []string{"validate", "--file", path})
	if err == nil || !strings.HasPrefix(err.Error(), "the config of 2 nodes is invalid:\nnodes n1, n2: cluster.yaml: ") || strings.Count(err.Error(), "\n") != 1 {
		t.Errorf("validate = %v, want the broken cluster.yaml named once for n1 and n2", err)
	}
}

// TestValidateWarnsOfUnencryptedState proves that validate warns only about nodes whose SystemDisk
// leaves STATE unencrypted. STATE contains the node's keys and secrets.
func TestValidateWarnsOfUnencryptedState(t *testing.T) {
	ta := newTestApp(t)
	ta.withoutSecrets(t)
	unencrypted := strings.Replace(n1SystemDisk, "spec: {disk: {serial: chalk-target}}", "spec: {disk: {serial: chalk-target}, encryption: {mode: none}}", 1)
	path := writeFleet(t, ta.dir, unencrypted, n1Network)
	if err := ta.run(context.Background(), []string{"validate", "--file", path}); err != nil {
		t.Fatal(err)
	}
	if want := "warning: node n1: its SystemDisk's encryption.mode is none, so STATE, which holds the node's keys and secrets, is not encrypted\n"; ta.stderr.String() != want {
		t.Errorf("stderr = %q, want %q", ta.stderr, want)
	}
	if !strings.Contains(ta.stdout.String(), "n1: valid") {
		t.Errorf("stdout = %q, want n1 valid", ta.stdout)
	}
	ta.stderr.Reset()
	path = writeFleet(t, ta.dir)
	if err := ta.run(context.Background(), []string{"validate", "--file", path}); err != nil {
		t.Fatal(err)
	}
	if ta.stderr.Len() != 0 {
		t.Errorf("stderr = %q for an encrypted STATE, want nothing", ta.stderr)
	}
}

// TestValidateRefusesAKeyNoCredentialCanCarry proves that validate refuses a secretRef whose key is
// not valid as the name of the credential file the node writes for it. The node refuses it too.
func TestValidateRefusesAKeyNoCredentialCanCarry(t *testing.T) {
	ta := newTestApp(t)
	ta.withoutSecrets(t)
	secret := "apiVersion: chalkos.dev/v1alpha1\nkind: Secret\nmetadata: {name: ghcr}\nspec: {data: {\"a/b\": token}}\n"
	registry := "apiVersion: oci.chalkos.dev/v1alpha1\nkind: Registry\nmetadata: {name: ghcr}\nspec: {host: ghcr.io, username: bot, password: {secretRef: {name: ghcr, key: a/b}}}\n"
	path := writeFleet(t, ta.dir, n1SystemDisk, n1Network, secret, registry)
	if err := ta.run(context.Background(), []string{"validate", "--file", path}); err == nil || !strings.Contains(err.Error(), `key "a/b" of Secret "ghcr" cannot name a credential`) {
		t.Errorf("validate of a key with a slash = %v", err)
	}
}

// TestValidateEachNodesImage proves that each node's config is checked against its own image's
// directory, and that a node whose image directory has no image is reported.
func TestValidateEachNodesImage(t *testing.T) {
	ta := newTestApp(t)
	path := writeNodes(t, ta.dir, []testNode{{"n2", "", "node-metal"}, {"n1", "", "plain-metal"}}, nil)
	writeImageDir(t, filepath.Join(ta.dir, "images", "node-metal"), "node-metal", "metal", testRootHash, false)
	err := ta.run(context.Background(), []string{"validate", "--file", path})
	if err == nil || !strings.Contains(err.Error(), "the config of 1 node is invalid") ||
		!strings.Contains(err.Error(), "images/plain-metal has no metadata.json; build the image or link its directory there") {
		t.Errorf("validate without n1's image = %v", err)
	}
	if !strings.Contains(ta.stdout.String(), "n2: valid for the image node-metal (node-metal on metal, root hash ") {
		t.Errorf("stdout = %q, want n2 valid", ta.stdout)
	}
	// A mirror endpoint with plain HTTP is refused unless a Registry allows it for that host.
	mirror := "apiVersion: oci.chalkos.dev/v1alpha1\nkind: Mirror\nmetadata: {name: local}\nspec: {registry: \"localhost:5000\", endpoints: [\"http://10.0.2.100:5000\"]}\n"
	data, _ := os.ReadFile(filepath.Join(ta.dir, "nodes", "n2.yaml"))
	writeFile(t, filepath.Join(ta.dir, "nodes", "n2.yaml"), string(data)+"---\n"+mirror)
	if err := ta.run(context.Background(), []string{"validate", "n2", "--file", path}); err == nil || !strings.Contains(err.Error(), "node n2: ") || !strings.Contains(err.Error(), "is plain HTTP, which nothing authenticates; give 10.0.2.100:5000 a Registry with insecure: true") {
		t.Errorf("validate of a plain HTTP mirror = %v", err)
	}
}

// testNode is a node of a test cluster: its name, its image's flavor ("" for a plain image) and its
// image's name.
type testNode struct{ name, flavor, image string }

// writeNodes writes the cluster files of the cluster lab with the nodes and returns their path. The
// i-th node is at 10.0.0.<11+i> on metal, and all nodes share testClusterYAML. The nodes of each
// image form the pool pool-<image>. The cluster has the flavor of its nodes' images, if any.
//
// images gives the directory of an image by name; the default is images/<image> below dir. The
// value oci:<reference> is a reference in a registry instead.
func writeNodes(t *testing.T, dir string, nodes []testNode, images map[string]string) string {
	t.Helper()
	var defined, order []string
	listed := map[string]string{}
	for i, n := range nodes {
		docs := []string{n1SystemDisk,
			fmt.Sprintf("apiVersion: networkd.chalkos.dev/v1alpha1\nkind: Network\nmetadata: {name: 10-uplink}\nspec: {network: {address: [10.0.0.%d/24]}}\n", 11+i)}
		if ref, ok := strings.CutPrefix(images[n.image], "oci:"); ok {
			host, _, _ := strings.Cut(ref, "/")
			docs = append(docs, insecureRegistry(host))
		}
		writeFile(t, filepath.Join(dir, "nodes", n.name+".yaml"), strings.Join(docs, "---\n"))
		if _, ok := listed[n.image]; !ok {
			order = append(order, n.image)
			image := images[n.image]
			if image == "" {
				image = filepath.Join(dir, "images", n.image)
			}
			if ref, ok := strings.CutPrefix(image, "oci:"); ok {
				defined = append(defined, fmt.Sprintf("    %s: {source: {oci: %q}}\n", n.image, ref))
			} else {
				defined = append(defined, fmt.Sprintf("    %s: {source: {directory: %q}}\n", n.image, image))
			}
		}
		listed[n.image] += fmt.Sprintf("    %s: {address: 10.0.0.%d, files: [nodes/%s.yaml]}\n", n.name, 11+i, n.name)
	}
	clusterSpec := "spec:\n"
	if i := slices.IndexFunc(nodes, func(n testNode) bool { return n.flavor != "" }); i >= 0 {
		clusterSpec += "  flavor: " + nodes[i].flavor + "\n"
	}
	docs := []string{
		"apiVersion: fleet.chalkos.dev/v1alpha1\nkind: Cluster\nmetadata: {name: lab}\n" + clusterSpec + "  images:\n" + strings.Join(defined, "") + "  files: [cluster.yaml]\n",
	}
	for _, image := range order {
		docs = append(docs, fmt.Sprintf("apiVersion: fleet.chalkos.dev/v1alpha1\nkind: MachinePool\nmetadata: {name: pool-%s}\nspec:\n  clusterRef: {name: lab}\n  imageName: %s\n  machines:\n%s", image, image, listed[image]))
	}
	writeFile(t, filepath.Join(dir, "cluster.yaml"), testClusterYAML)
	writeFile(t, filepath.Join(dir, "chalkos.yaml"), strings.Join(docs, "---\n"))
	return filepath.Join(dir, "chalkos.yaml")
}

// fleetVersion returns the version of n1's config in the cluster files at path.
func fleetVersion(t *testing.T, path string) string {
	t.Helper()
	c, err := (&app{}).loadAt(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	v, err := c.version("n1")
	if err != nil {
		t.Fatal(err)
	}
	return v
}

// n1Host gives n1 the hostname n1.lab.
const n1Host = "apiVersion: chalkos.dev/v1alpha1\nkind: Host\nmetadata: {name: default}\nspec: {hostname: n1.lab}\n"

// TestInstallFromTheFleet installs n1 in place with its config from the cluster files. The config
// must not contain the image's root hash. The node certificate must contain n1's hostname and
// static address.
func TestInstallFromTheFleet(t *testing.T) {
	ta := newTestApp(t)
	path := writeFleet(t, ta.dir, n1Host, n1SystemDisk, n1Network)
	s := sdktest.Maintenance()
	var got install.Request
	s.InPlace = func(_ context.Context, req install.Request, _ []byte) error { got = req; return nil }
	addr := ta.startNode(t, s)
	if err := ta.run(context.Background(), []string{"install", "n1", "--insecure", "--file", path, "--address", addr}); err != nil {
		t.Fatal(err)
	}
	if got.Config.Version != fleetVersion(t, path) {
		t.Fatalf("install request config = %+v, want the cluster files'", got.Config)
	}
	for _, d := range got.Config.Documents {
		if _, ok := d.Object["spec"].(map[string]any)["rootHash"]; ok {
			t.Errorf("%s names a root hash: %v", d, d.Object)
		}
	}
	cert, err := pki.VerifyNode(string(got.NodeCertificate), string(got.NodeKey), ta.secrets.CA.Current.Certificate, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if err := cert.Leaf.VerifyHostname("n1.lab"); err != nil {
		t.Errorf("node certificate: %v", err)
	}
	if ips := cert.Leaf.IPAddresses; len(ips) != 1 || !ips[0].Equal(net.ParseIP("10.0.0.11")) {
		t.Errorf("node certificate addresses = %v, want the static address", ips)
	}
}

// TestInstallTakesItsImageFromTheFleet proves that install without --image sends the node's image
// from the cluster files. It refuses an image directory whose metadata.json belongs to another
// build than its image.
func TestInstallTakesItsImageFromTheFleet(t *testing.T) {
	ta := newTestApp(t)
	img := testUpgradeImage(t, "test-metal", "0.1.0")
	writeFile(t, filepath.Join(img, "repart.d", "50-state.conf"), "[Partition]\nLabel=state\n")
	path := writeFleet(t, ta.dir)
	writeFile(t, path, strings.Replace(testFleetYAML, "directory: images/test-metal", "directory: "+img, 1))
	s := sdktest.Maintenance()
	s.Installer = true
	var got install.PartsRequest
	var checked install.Checked
	checkingFromParts(s, newCheckerStore(t), &got, new([]byte), &checked)
	addr := ta.startNode(t, s)
	args := []string{"install", "n1", "--fingerprint", s.Fingerprint, "--file", path, "--address", addr}
	if err := ta.run(context.Background(), args); err != nil {
		t.Fatal(err)
	}
	if len(got.Image.RootHash) == 0 || checked.Config.Version == "" {
		t.Errorf("install request = %+v, checked config %+v", got, checked.Config)
	}
	md, _ := os.ReadFile(filepath.Join(img, "metadata.json"))
	writeFile(t, filepath.Join(img, "metadata.json"), strings.Replace(string(md), hex.EncodeToString(got.Image.RootHash), testRootHash, 1))
	if err := ta.run(context.Background(), args); err == nil || !strings.Contains(err.Error(), "metadata.json names the root hash "+testRootHash) {
		t.Errorf("an image of another build = %v", err)
	}
}

// TestStatusComparesWithTheFleet proves that status says whether a node runs the config and the
// platform of the cluster files. A new build of the image does not change the config. After a
// config change, status says which command delivers it.
func TestStatusComparesWithTheFleet(t *testing.T) {
	ta := newTestApp(t)
	path := writeFleet(t, ta.dir)
	s, _ := installedNode(t, ta, []byte(`{}`))
	addr := ta.startNode(t, s)
	args := func(cmd ...string) []string { return append(cmd, "--file", path, "--address", addr) }
	if err := ta.run(context.Background(), args("config", "apply", "n1")); err != nil {
		t.Fatal(err)
	}
	ta.stdout.Reset()
	if err := ta.run(context.Background(), args("status", "n1")); err != nil {
		t.Fatal(err)
	}
	if out := ta.stdout.String(); !strings.Contains(out, "config "+fleetVersion(t, path)+" (the cluster files')") || !strings.Contains(out, "platform metal (the cluster files')") {
		t.Errorf("status = %q", out)
	}
	// The root hash is not part of the config, so after a new build of the image the node still
	// runs the config of the cluster files.
	version := fleetVersion(t, path)
	writeImageDir(t, filepath.Join(ta.dir, "images", "test-metal"), "test-metal", "metal", strings.Repeat("cd", 32), false)
	ta.stdout.Reset()
	if err := ta.run(context.Background(), args("status", "n1")); err != nil {
		t.Fatal(err)
	}
	if out := ta.stdout.String(); fleetVersion(t, path) != version || !strings.Contains(out, "config "+version+" (the cluster files')") {
		t.Errorf("status after a new build of the image = %q", out)
	}
	writeFile(t, filepath.Join(ta.dir, "nodes", "n1.yaml"), strings.Join([]string{n1SystemDisk, strings.Replace(n1Network, "10.0.0.11", "10.0.0.12", 1)}, "---\n"))
	ta.stdout.Reset()
	if err := ta.run(context.Background(), args("status", "n1")); err != nil {
		t.Fatal(err)
	}
	// config apply checks the config against the image the node runs. A node with another image
	// than the cluster files' gets the config with the upgrade instead.
	if out := ta.stdout.String(); !strings.Contains(out, "(not the cluster files'; chalkctl upgrade n1 delivers it with the image test-metal)") {
		t.Errorf("status after a change on another image = %q", out)
	}
	writeImageDir(t, filepath.Join(ta.dir, "images", "test-metal"), "test-metal", "metal", testRootHash, false)
	ta.stdout.Reset()
	if err := ta.run(context.Background(), args("status", "n1")); err != nil {
		t.Fatal(err)
	}
	if out := ta.stdout.String(); !strings.Contains(out, "(not the cluster files'; chalkctl config apply n1 delivers it)") {
		t.Errorf("status after a change = %q", out)
	}
}

// TestAddressFromTheFleet proves that a node is reached at --address, or else at its address in the
// cluster files. With neither, the error asks for --address.
func TestAddressFromTheFleet(t *testing.T) {
	dir := t.TempDir()
	path := writeFleet(t, dir)
	c, err := (&app{}).loadAt(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	if addr, source, err := c.address("", "n1"); err != nil || addr != "10.0.0.11" || source != "the cluster files "+path {
		t.Errorf("address = %q, %q, %v", addr, source, err)
	}
	if addr, source, err := c.address("10.9.9.9", "n1"); err != nil || addr != "10.9.9.9" || source != "--address" {
		t.Errorf("address with --address = %q, %q, %v", addr, source, err)
	}
	writeFile(t, path, strings.Replace(testFleetYAML, "address: 10.0.0.11, ", "", 1))
	if c, err = (&app{}).loadAt(context.Background(), path); err != nil {
		t.Fatal(err)
	}
	if _, _, err := c.address("", "n1"); err == nil || !strings.Contains(err.Error(), "name no address of n1; pass --address") {
		t.Errorf("address without one = %v", err)
	}
}

// TestSecretsOnlyFromTheFlag proves that the secrets come from the file of --secrets, or from
// standard input for "-". A secrets file beside the cluster files is not read.
func TestSecretsOnlyFromTheFlag(t *testing.T) {
	ta := newTestApp(t)
	path := writeFleet(t, ta.dir)
	want, _ := clustersecrets.RecoveryKey(ta.secrets.RecoverySecret, "n1")
	recoveryKey := []string{"recovery-key", "n1", "--file", path}
	// ta.app.run does not add the test's --secrets flag.
	if err := ta.app.run(context.Background(), recoveryKey); err == nil || !strings.Contains(err.Error(), "--secrets") {
		t.Errorf("recovery-key with secrets.json beside the cluster files = %v, want --secrets named", err)
	}
	data, err := os.ReadFile(filepath.Join(ta.dir, "secrets.json"))
	if err != nil {
		t.Fatal(err)
	}
	for _, secrets := range []string{filepath.Join(ta.dir, "secrets.json"), "-"} {
		ta.stdin = bytes.NewReader(data)
		ta.stdout.Reset()
		if err := ta.app.run(context.Background(), append(recoveryKey, "--secrets", secrets)); err != nil {
			t.Fatal(err)
		}
		if got := strings.TrimSpace(ta.stdout.String()); got != want {
			t.Errorf("recovery key from %s = %q, want %q", secrets, got, want)
		}
	}
}

// TestStatusWithTheContextsClientFile proves that status uses the client file of the current
// context when no secrets file is given. Without a context, the error mentions --client and
// --secrets.
func TestStatusWithTheContextsClientFile(t *testing.T) {
	ta := newTestApp(t)
	path := writeFleet(t, ta.dir)
	s, _ := installedNode(t, ta, []byte(`{}`))
	addr := ta.startNode(t, s)
	status := []string{"status", "n1", "--file", path, "--address", addr}
	// ta.app.run does not add the test's --secrets flag.
	if err := ta.app.run(context.Background(), status); err == nil || !strings.Contains(err.Error(), "pass --client or --secrets") {
		t.Errorf("status without a secrets file or a client file = %v, want --client and --secrets named", err)
	}
	reader := ta.writeConfig(t, "alice", pki.RoleReader, 24*time.Hour, time.Now())
	ta.setContext(t, "lab", contexts.Context{Client: reader})
	ta.stdout.Reset()
	if err := ta.app.run(context.Background(), status); err != nil || !strings.Contains(ta.stdout.String(), "(the cluster files')") {
		t.Errorf("status with a reader's client file = %v, %q", err, ta.stdout)
	}
}

// TestCommandsThatNeedFleetDocuments proves that these commands fail without cluster files before
// they read any credentials. An upgrade without --image says that only cluster files give the
// images.
func TestCommandsThatNeedFleetDocuments(t *testing.T) {
	ta := newTestApp(t)
	ta.withoutSecrets(t)
	for _, args := range [][]string{
		{"install", "n1", "--insecure"}, {"config", "apply", "n1"}, {"storage", "reset", "n1", "var"}, {"node", "renew", "n1"},
	} {
		err := ta.run(context.Background(), append(args, "--address", "127.0.0.1:1"))
		if err == nil || !strings.Contains(err.Error(), "needs cluster files") {
			t.Errorf("%s = %v, want a refusal naming the cluster files", strings.Join(args, " "), err)
		}
	}
	operator := ta.writeConfig(t, "alice", pki.RoleOperator, 24*time.Hour, time.Now())
	if err := ta.run(context.Background(), []string{"upgrade", "--client", operator}); err == nil || !strings.Contains(err.Error(), "which needs cluster files") {
		t.Errorf("upgrade without --image or cluster files = %v", err)
	}
}

// TestImageLineOfAStagedImage checks the advice about a node's image. If the cluster files' image
// is active, the advice is to reboot; if it is only staged, to activate it. Another image in the
// inactive slot is no reason to reboot. If the image's directory cannot be read, the line says why
// the store was not compared.
func TestImageLineOfAStagedImage(t *testing.T) {
	dir := t.TempDir()
	c, err := (&app{}).loadAt(context.Background(), writeFleet(t, dir))
	if err != nil {
		t.Fatal(err)
	}
	other := bytes.Repeat([]byte{0xcd}, 32)
	want, _ := hex.DecodeString(testRootHash)
	if got := (nodeFleet{c, "n1"}).ImageLine(&nodev1.BootStatus{Running: &nodev1.BootImage{RootHash: want}}); got != "" {
		t.Errorf("the line of the image the config names = %q", got)
	}
	running := &nodev1.BootImage{RootHash: other, Generation: 1}
	active := &nodev1.BootStatus{Running: running, Staged: &nodev1.BootImage{RootHash: want, Generation: 2, Tag: "v1.5.0"}, StagedState: nodev1.SlotState_SLOT_STATE_ACTIVE}
	if got := (nodeFleet{c, "n1"}).ImageLine(active); !strings.Contains(got, "it has "+testRootHash[:12]+" (v1.5.0) active, which it boots with its next reboot: chalkctl node reboot n1") {
		t.Errorf("the line of an active image = %q", got)
	}
	staged := &nodev1.BootStatus{Running: running, Staged: active.Staged, StagedState: nodev1.SlotState_SLOT_STATE_STAGED}
	if got := (nodeFleet{c, "n1"}).ImageLine(staged); !strings.Contains(got, "it has "+testRootHash[:12]+" (v1.5.0) staged: chalkctl node activate n1 makes it boot next") {
		t.Errorf("the line of a staged image = %q", got)
	}
	if got := (nodeFleet{c, "n1"}).ImageLine(&nodev1.BootStatus{Running: running, Staged: &nodev1.BootImage{RootHash: bytes.Repeat([]byte{0xee}, 32), Generation: 2}, StagedState: nodev1.SlotState_SLOT_STATE_ACTIVE}); strings.Contains(got, "node reboot") || !strings.Contains(got, "chalkctl upgrade n1 installs that image") {
		t.Errorf("the line of another image staged = %q", got)
	}
	knownGood := &nodev1.BootStatus{Running: running, Staged: active.Staged, StagedState: nodev1.SlotState_SLOT_STATE_ACTIVE, StagedKnownGood: true}
	if got := (nodeFleet{c, "n1"}).ImageLine(knownGood); !strings.Contains(got, "it has "+testRootHash[:12]+" (v1.5.0) active as its known-good image, which it boots with the config it last ran at its next reboot: chalkctl node reboot n1") {
		t.Errorf("the line of a known-good image = %q", got)
	}
	// Now the config line. A node with another image gets the config together with the cluster
	// files' image. If another image is in the inactive slot, it must accept each delivery too.
	otherStaged := &nodev1.BootStatus{Running: &nodev1.BootImage{RootHash: want}, Staged: &nodev1.BootImage{RootHash: other, Generation: 2}, StagedState: nodev1.SlotState_SLOT_STATE_STAGED}
	for boot, wantState := range map[*nodev1.BootStatus]string{
		active:             "not the cluster files'; it comes with the image test-metal in the inactive slot",
		staged:             "not the cluster files'; it comes with the image test-metal in the inactive slot",
		knownGood:          "not the cluster files'; the node boots the image test-metal next with the config it last ran; once it runs it, chalkctl config apply n1 delivers it",
		otherStaged:        "not the cluster files'; chalkctl config apply n1 delivers it if the image " + hex.EncodeToString(other)[:12] + " in the inactive slot, which is not the cluster files', accepts it too",
		{Running: running}: "not the cluster files'; chalkctl upgrade n1 delivers it with the image test-metal",
	} {
		if got := (nodeFleet{c, "n1"}).ConfigState(&nodev1.StatusResponse{ConfigVersion: "old", Boot: boot}); got != wantState {
			t.Errorf("the config line of %v = %q, want %q", boot, got, wantState)
		}
	}
	if err := os.Remove(filepath.Join(dir, "images", "test-metal", "metadata.json")); err != nil {
		t.Fatal(err)
	}
	if c, err = (&app{}).loadAt(context.Background(), filepath.Join(dir, "chalkos.yaml")); err != nil {
		t.Fatal(err)
	}
	if got := (nodeFleet{c, "n1"}).ImageLine(&nodev1.BootStatus{Running: running}); !strings.Contains(got, "its store is not compared with its image in the cluster files: ") || !strings.Contains(got, "has no metadata.json") {
		t.Errorf("the line without the image's directory = %q", got)
	}
}

// passwordSystemDisk is n1's system disk with a password as the fallback.
const passwordSystemDisk = "apiVersion: storage.chalkos.dev/v1alpha1\nkind: SystemDisk\nmetadata: {name: system}\nspec: {disk: {serial: chalk-target}, encryption: {fallback: password}}\n"

// TestPartialClusterRefusals proves that commands that need the nodes' config fail without cluster
// files, even with the secrets file present.
func TestPartialClusterRefusals(t *testing.T) {
	ta := newTestApp(t)
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"rotate", "lab/ca"}, "rotate needs cluster files"},
		{[]string{"recovery-key", "n1"}, "recovery-key needs cluster files"},
	} {
		if err := ta.run(context.Background(), tc.args); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s = %v, want %q", strings.Join(tc.args, " "), err, tc.want)
		}
	}
}

// Without --file, a command uses the context's cluster files. This includes validate. --file wins
// over the context.
func TestFleetFromContext(t *testing.T) {
	ta := newTestApp(t)
	ta.withoutSecrets(t)
	path := writeFleet(t, ta.dir)
	missing := filepath.Join(ta.dir, "missing.yaml")
	ctx := context.Background()

	ta.setContext(t, "lab", contexts.Context{File: path})
	if err := ta.run(ctx, []string{"validate"}); err != nil {
		t.Errorf("validate with the context's file: %v", err)
	}
	ta.setContext(t, "lab", contexts.Context{File: missing})
	if err := ta.run(ctx, []string{"validate"}); err == nil || !strings.Contains(err.Error(), missing) {
		t.Errorf("validate with the context's missing file: %v, want an error naming it", err)
	}
	if err := ta.run(ctx, []string{"validate", "--file", path}); err != nil {
		t.Errorf("validate with --file over the context's: %v", err)
	}
}

// demoSchema returns the schema of the Demo kind. fixed lists fields of its spec that must be the
// same on every node of a cluster, such as mode, which defaults to safe, or token, which defaults
// to null.
func demoSchema(t *testing.T, fixed ...string) string {
	t.Helper()
	data, err := os.ReadFile(schematest.Path(t, filepath.Join(schematest.Image, "demo.example.org_v1alpha1_Demo.json")))
	if err != nil {
		t.Fatal(err)
	}
	var s map[string]any
	if err := json.Unmarshal(data, &s); err != nil {
		t.Fatal(err)
	}
	props := s["properties"].(map[string]any)["spec"].(map[string]any)["properties"].(map[string]any)
	for _, f := range fixed {
		props[f].(map[string]any)["x-chalkos-fixed"] = "cluster"
	}
	if data, err = json.Marshal(s); err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// writeDemoSchema writes the schema of demoSchema to the image directory dir.
func writeDemoSchema(t *testing.T, dir string, fixed ...string) {
	t.Helper()
	writeFile(t, filepath.Join(dir, "schemas", "demo.example.org_v1alpha1_Demo.json"), demoSchema(t, fixed...))
}

// writeDemoNode writes the node's file in dir, like writeNodes does for the i-th node. It adds a
// Demo document d with the given spec, and the documents extra.
func writeDemoNode(t *testing.T, dir, node string, i int, spec string, extra ...string) {
	t.Helper()
	docs := append([]string{
		n1SystemDisk,
		fmt.Sprintf("apiVersion: networkd.chalkos.dev/v1alpha1\nkind: Network\nmetadata: {name: 10-uplink}\nspec: {network: {address: [10.0.0.%d/24]}}\n", 11+i),
		"apiVersion: demo.example.org/v1alpha1\nkind: Demo\nmetadata: {name: d}\nspec: " + spec + "\n",
	}, extra...)
	writeFile(t, filepath.Join(dir, "nodes", node+".yaml"), strings.Join(docs, "---\n"))
}

// demoSecret is the Secret demo, for a Demo's token to refer to.
const demoSecret = "apiVersion: chalkos.dev/v1alpha1\nkind: Secret\nmetadata: {name: demo}\nspec: {data: {token: s3cret}}\n"

// Some fields must be the same on every node of a cluster. validate refuses cluster files whose
// nodes disagree on them. The error has both nodes, the document, and every such field with both
// values, once per pair of nodes. A default counts as equal to the same value written out. Invalid
// nodes are not compared.
func TestValidateRefusesNodesThatDisagreeOnAFixedField(t *testing.T) {
	ta := newTestApp(t)
	ta.withoutSecrets(t)
	path := writeNodes(t, ta.dir, []testNode{{"n1", "", "test-metal"}, {"n2", "", "test-metal"}, {"n3", "", "test-metal"}, {"n4", "", "test-metal"}}, nil)
	image := filepath.Join(ta.dir, "images", "test-metal")
	writeImageDir(t, image, "test-metal", "metal", testRootHash, false)
	writeDemoSchema(t, image, "mode", "token")
	writeDemoNode(t, ta.dir, "n1", 0, "{name: one, mode: safe}")
	writeDemoNode(t, ta.dir, "n2", 1, "{name: two}")
	writeDemoNode(t, ta.dir, "n3", 2, "{name: three}")
	writeDemoNode(t, ta.dir, "n4", 3, "{name: four}")
	if err := ta.run(context.Background(), []string{"validate", "--file", path}); err != nil {
		t.Fatalf("validate of nodes that agree by the default: %v", err)
	}
	writeDemoNode(t, ta.dir, "n1", 0, "{name: one, mode: fast, token: {secretRef: {name: demo, key: token}}}", demoSecret)
	writeDemoNode(t, ta.dir, "n4", 3, "{name: four, mode: slow}")
	want := []string{
		`the nodes n1 and n2 disagree on fields every node of the cluster holds alike: Demo d: spec.mode is "fast" on n1 and "safe" on n2; Demo d: spec.token is {"secretRef":{"key":"token","name":"demo"}} on n1 and unset on n2; give every node of the cluster the same value`,
		`the nodes n1 and n3 disagree on fields every node of the cluster holds alike: Demo d: spec.mode is "fast" on n1 and "safe" on n3; Demo d: spec.token is {"secretRef":{"key":"token","name":"demo"}} on n1 and unset on n3; give every node of the cluster the same value`,
	}
	err := ta.run(context.Background(), []string{"validate", "--file", path})
	if err == nil || !strings.HasPrefix(err.Error(), "the config of 1 node is invalid:\nnode n4: ") || !strings.HasSuffix(err.Error(), "\n"+strings.Join(want, "\n")) || strings.Count(err.Error(), "disagree") != 2 {
		t.Errorf("validate = %v, want n4 invalid and %q", err, want)
	}
	// validate -o json lists the pairs separately from the nodes, whose own checks pass.
	ta.stdout.Reset()
	if err := ta.run(context.Background(), []string{"validate", "-o", "json", "--file", path}); err == nil {
		t.Error("validate -o json of nodes that disagree passed")
	}
	var out validation
	if err := json.Unmarshal(ta.stdout.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(out.Disagreements, want) || !out.Nodes[0].Valid || out.Nodes[3].Valid {
		t.Errorf("validate -o json = %+v, want the disagreements %q", out, want)
	}
	// A single named node is still compared with every other node.
	if err := ta.run(context.Background(), []string{"validate", "n2", "--file", path}); err == nil || !strings.Contains(err.Error(), `the nodes n2 and n1 disagree on fields every node of the cluster holds alike: Demo d: spec.mode is "safe" on n2 and "fast" on n1`) {
		t.Errorf("validate n2 = %v", err)
	}
	// config apply uses the same function to compare the node with every other node of the cluster
	// files. Without cluster files nothing is compared.
	c, err := (&app{}).loadAt(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	ct, err := c.imageContractOf("n2")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.fixedAcross(ct, "n2", c.NodeNames()); err == nil || !strings.Contains(err.Error(), `Demo d: spec.mode is "safe" on n2 and "fast" on n1`) {
		t.Errorf("fixedAcross = %v", err)
	}
	if _, err := (&app{}).partialCluster().fixedAcross(ct, "n2", nil); err != nil {
		t.Errorf("fixedAcross on a partial cluster = %v", err)
	}
}

// Each node's config gets the defaults of its own image. Two nodes that both omit a marked field
// therefore disagree if their images have different defaults.
func TestValidateComparesWithEachNodesDefaults(t *testing.T) {
	ta := newTestApp(t)
	ta.withoutSecrets(t)
	path := writeNodes(t, ta.dir, []testNode{{"n1", "", "safe"}, {"n2", "", "fast"}}, nil)
	writeImageDir(t, filepath.Join(ta.dir, "images", "safe"), "safe", "metal", testRootHash, false)
	writeDemoSchema(t, filepath.Join(ta.dir, "images", "safe"), "mode")
	writeImageDir(t, filepath.Join(ta.dir, "images", "fast"), "fast", "metal", testRootHash, false)
	writeFile(t, filepath.Join(ta.dir, "images", "fast", "schemas", "demo.example.org_v1alpha1_Demo.json"),
		strings.Replace(demoSchema(t, "mode"), `"default":"safe"`, `"default":"fast"`, 1))
	writeDemoNode(t, ta.dir, "n1", 0, "{name: one}")
	writeDemoNode(t, ta.dir, "n2", 1, "{name: two}")
	want := `the nodes n1 and n2 disagree on fields every node of the cluster holds alike: Demo d: spec.mode is "safe" on n1 and "fast" on n2; give every node of the cluster the same value`
	if err := ta.run(context.Background(), []string{"validate", "--file", path}); err == nil || err.Error() != want {
		t.Errorf("validate = %v, want %q", err, want)
	}
}

// It is enough that one node's image marks a field on which two nodes differ. validate reports the
// pair once, whichever node it checks.
func TestValidateComparesByEitherNodesImage(t *testing.T) {
	ta := newTestApp(t)
	ta.withoutSecrets(t)
	path := writeNodes(t, ta.dir, []testNode{{"n1", "", "marked"}, {"n2", "", "unmarked"}}, nil)
	writeImageDir(t, filepath.Join(ta.dir, "images", "marked"), "marked", "metal", testRootHash, false)
	writeDemoSchema(t, filepath.Join(ta.dir, "images", "marked"), "mode")
	writeImageDir(t, filepath.Join(ta.dir, "images", "unmarked"), "unmarked", "metal", testRootHash, false)
	writeDemoSchema(t, filepath.Join(ta.dir, "images", "unmarked"))
	writeDemoNode(t, ta.dir, "n1", 0, "{name: one, mode: fast}")
	writeDemoNode(t, ta.dir, "n2", 1, "{name: two}")
	for _, tc := range []struct {
		args []string
		want string
	}{
		{nil, `the nodes n1 and n2 disagree on fields every node of the cluster holds alike: Demo d: spec.mode is "fast" on n1 and "safe" on n2; give every node of the cluster the same value`},
		{[]string{"n2"}, `the nodes n2 and n1 disagree on fields every node of the cluster holds alike: Demo d: spec.mode is "safe" on n2 and "fast" on n1; give every node of the cluster the same value`},
	} {
		err := ta.run(context.Background(), append(append([]string{"validate"}, tc.args...), "--file", path))
		if err == nil || err.Error() != tc.want {
			t.Errorf("validate %v = %v, want %q", tc.args, err, tc.want)
		}
	}
}

// n1 is compared with n2 and n3, whose images cannot be read: one has a broken contract, the
// other's directory is missing.
//
//   - They are compared only on the fields that n1's image marks. Differences there are still
//     refused.
//   - A warning names each node whose image could not be read.
//   - validate reports n2 and n3 as invalid, but not n1.
func TestFixedFieldsWarnOfAnUnreadableContract(t *testing.T) {
	for _, tc := range []struct {
		name   string
		fixed  []string
		refuse string
	}{
		{"unmarked", nil, ""},
		{"marked", []string{"mode"}, `the nodes n1 and n2 disagree on fields every node of the cluster holds alike: Demo d: spec.mode is "safe" on n1 and "fast" on n2; give every node of the cluster the same value`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ta := newTestApp(t)
			ta.withoutSecrets(t)
			path := writeNodes(t, ta.dir, []testNode{{"n1", "", "test-metal"}, {"n2", "", "broken"}, {"n3", "", "absent"}}, nil)
			writeImageDir(t, filepath.Join(ta.dir, "images", "test-metal"), "test-metal", "metal", testRootHash, false)
			writeDemoSchema(t, filepath.Join(ta.dir, "images", "test-metal"), tc.fixed...)
			writeImageDir(t, filepath.Join(ta.dir, "images", "broken"), "broken", "metal", testRootHash, false)
			writeFile(t, filepath.Join(ta.dir, "images", "broken", "schemas", "demo.example.org_v1alpha1_Demo.json"), "{")
			writeDemoNode(t, ta.dir, "n1", 0, "{name: one, mode: safe}")
			writeDemoNode(t, ta.dir, "n2", 1, "{name: two, mode: fast}")
			writeDemoNode(t, ta.dir, "n3", 2, "{name: three, mode: safe}")
			warns := []string{
				"the image of node n2 cannot be read, so chalkctl compared node n1 with it only on the fields n1's image marks: ",
				"the image of node n3 cannot be read, so chalkctl compared node n1 with it only on the fields n1's image marks: ",
			}
			c, err := (&app{}).loadAt(context.Background(), path)
			if err != nil {
				t.Fatal(err)
			}
			ct, err := c.imageContractOf("n1")
			if err != nil {
				t.Fatal(err)
			}
			warnings, err := c.fixedAcross(ct, "n1", c.NodeNames())
			if tc.refuse == "" && err != nil || tc.refuse != "" && (err == nil || err.Error() != tc.refuse) {
				t.Errorf("fixedAcross = %v, want %q", err, tc.refuse)
			}
			// The comparison stops with the error for n2, so only n2's warning is returned.
			want := warns
			if tc.refuse != "" {
				want = warns[:1]
			}
			if len(warnings) != len(want) {
				t.Fatalf("fixedAcross warnings = %q, want %d starting %q", warnings, len(want), want)
			}
			for i, w := range want {
				if !strings.HasPrefix(warnings[i], w) {
					t.Errorf("fixedAcross warning %d = %q, want %q...", i, warnings[i], w)
				}
			}

			err = ta.run(context.Background(), []string{"validate", "--file", path})
			if err == nil || !strings.HasPrefix(err.Error(), "the config of 2 nodes is invalid:\n") {
				t.Errorf("validate = %v, want n2 and n3 invalid", err)
			}
			ta.stdout.Reset()
			ta.stderr.Reset()
			err = ta.run(context.Background(), []string{"validate", "n1", "--file", path})
			if tc.refuse == "" && err != nil || tc.refuse != "" && (err == nil || err.Error() != tc.refuse) {
				t.Errorf("validate n1 = %v, want %q", err, tc.refuse)
			}
			for _, w := range warns {
				if !strings.Contains(ta.stderr.String(), "warning: node n1: "+w) {
					t.Errorf("validate n1 printed %q, want the warning %q", ta.stderr.String(), w)
				}
			}
			ta.stdout.Reset()
			_ = ta.run(context.Background(), []string{"validate", "n1", "-o", "json", "--file", path})
			var out validation
			if err := json.Unmarshal(ta.stdout.Bytes(), &out); err != nil {
				t.Fatal(err)
			}
			if len(out.Warnings) < 2 || !strings.HasPrefix(out.Warnings[0], "node n1: "+warns[0]) || !strings.HasPrefix(out.Warnings[1], "node n1: "+warns[1]) {
				t.Errorf("validate n1 -o json warnings = %q, want first %q", out.Warnings, warns)
			}
		})
	}
}

// One image allows several documents of a kind per node and the other only one, so the nodes cannot
// be compared. validate and config apply's comparison then return an error with both nodes and the
// kind, whichever node is checked.
func TestFixedFieldsRefuseAKindDeclaredApart(t *testing.T) {
	ta := newTestApp(t)
	ta.withoutSecrets(t)
	path := writeNodes(t, ta.dir, []testNode{{"n1", "", "many"}, {"n2", "", "one"}}, nil)
	writeImageDir(t, filepath.Join(ta.dir, "images", "many"), "many", "metal", testRootHash, false)
	writeDemoSchema(t, filepath.Join(ta.dir, "images", "many"), "mode")
	writeImageDir(t, filepath.Join(ta.dir, "images", "one"), "one", "metal", testRootHash, false)
	writeFile(t, filepath.Join(ta.dir, "images", "one", "schemas", "demo.example.org_v1alpha1_Demo.json"),
		strings.Replace(demoSchema(t, "mode"), `"multiple":true`, `"multiple":false`, 1))
	writeDemoNode(t, ta.dir, "n1", 0, "{name: one}")
	writeDemoNode(t, ta.dir, "n2", 1, "{name: two}")
	kind := ": the images declare Demo (demo.example.org/v1alpha1) differently: one holds several per node, the other one"
	if err := ta.run(context.Background(), []string{"validate", "--file", path}); err == nil || err.Error() != "the nodes n1 and n2"+kind {
		t.Errorf("validate = %v, want the nodes n1 and n2%s", err, kind)
	}
	c, err := (&app{}).loadAt(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	ct, err := c.imageContractOf("n2")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.fixedAcross(ct, "n2", c.NodeNames()); err == nil || err.Error() != "the nodes n2 and n1"+kind {
		t.Errorf("fixedAcross = %v, want the nodes n2 and n1%s", err, kind)
	}
}

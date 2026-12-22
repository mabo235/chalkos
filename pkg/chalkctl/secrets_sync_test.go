package chalkctl

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"filippo.io/age"

	"github.com/chalkos-dev/chalkos/pkg/chalkctl/contexts"
	"github.com/chalkos-dev/chalkos/pkg/chalkctl/flavor"
	"github.com/chalkos-dev/chalkos/pkg/clustersecrets"
	"github.com/chalkos-dev/chalkos/pkg/clustersecrets/secretstest"
	imagecontract "github.com/chalkos-dev/chalkos/pkg/contract"
	"github.com/chalkos-dev/chalkos/pkg/materials"
	"github.com/chalkos-dev/chalkos/pkg/sdk"
	sdkmaterials "github.com/chalkos-dev/chalkos/pkg/sdk/materials"
	sdkrotation "github.com/chalkos-dev/chalkos/pkg/sdk/rotation"
	"github.com/chalkos-dev/chalkos/pkg/sdk/sdktest"
)

// acmedbDeclarations returns the declarations of a third party's image: a cluster token, and a
// replication CA if ca is set.
func acmedbDeclarations(ca bool) *materials.Declarations {
	d := &materials.Declarations{
		APIVersion: materials.APIVersion,
		Flavor:     "acmedb",
		Materials:  map[string]materials.Material{"clusterToken": {Type: materials.Random, Bytes: 32}},
	}
	if ca {
		d.Materials["replicationCA"] = materials.Material{Type: materials.X509CA, Subject: &materials.Subject{CommonName: "acmedb replication"}, Algorithm: "ecdsa-p256", Lifetime: "5y"}
	}
	return d
}

// writeDeclarations writes the declarations as secrets.json into the image directory dir, with a
// metadata.json for the same flavor.
func writeDeclarations(t *testing.T, dir string, d *materials.Declarations) {
	t.Helper()
	data, err := json.Marshal(d)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(dir, materials.File), string(data))
	writeFile(t, filepath.Join(dir, "metadata.json"), `{"schemaVersion": 0, "name": "`+filepath.Base(dir)+`", "platform": "metal", "flavor": "`+d.Flavor+`"}`)
}

// syncFleet writes cluster files for the given clusters into dir and returns their path. The image
// of a pool is in the directory images/<image>.
func syncFleet(t *testing.T, dir string, clusters ...syncCluster) string {
	t.Helper()
	var docs []string
	for _, c := range clusters {
		flavor := ""
		if c.flavor != "" {
			flavor = "flavor: " + c.flavor + ", "
		}
		var images []string
		for _, p := range c.pools {
			if image := p[1] + ": {source: {directory: images/" + p[1] + "}}"; !slices.Contains(images, image) {
				images = append(images, image)
			}
		}
		docs = append(docs, "apiVersion: fleet.chalkos.dev/v1alpha1\nkind: Cluster\nmetadata: {name: "+c.name+"}\nspec: {"+flavor+"images: {"+strings.Join(images, ", ")+"}, files: [cluster.yaml]}\n")
		for _, p := range c.pools {
			docs = append(docs, "apiVersion: fleet.chalkos.dev/v1alpha1\nkind: MachinePool\nmetadata: {name: "+p[0]+"}\nspec:\n  clusterRef: {name: "+c.name+"}\n  imageName: "+p[1]+"\n  machines:\n    "+p[0]+"-n1: {address: 10.0.0.11}\n")
		}
	}
	writeFile(t, filepath.Join(dir, "cluster.yaml"), "")
	path := filepath.Join(dir, "chalkos.yaml")
	writeFile(t, path, strings.Join(docs, "---\n"))
	return path
}

// syncCluster describes a cluster for syncFleet. Each pool is a pair of pool name and image name.
type syncCluster struct {
	name, flavor string
	pools        [][2]string
}

// TestGenSecretsWithFleetDocuments checks that gen secrets needs a cluster, from --cluster or the
// context. It generates the materials declared by those of the cluster's images that are built, and
// lists an image that is not built yet.
func TestGenSecretsWithFleetDocuments(t *testing.T) {
	ta := newTestApp(t)
	dir := t.TempDir()
	path := syncFleet(t, dir, syncCluster{"lab", "chalktest", [][2]string{{"cp", "node-metal"}}}, syncCluster{"edge", "edgeos", [][2]string{{"edges", "edge-metal"}}})
	writeDeclarations(t, filepath.Join(dir, "images", "node-metal"), secretstest.Declarations())
	out := filepath.Join(dir, "out")
	os.Mkdir(out, 0o755)
	err := ta.run(context.Background(), []string{"gen", "secrets", "--plaintext", "--file", path, "--out", out})
	if want := "gen secrets needs --cluster or a context"; err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("gen secrets = %v, want %q", err, want)
	}
	ta.setContext(t, "lab", contexts.Context{File: path, Cluster: "lab"})
	if err := ta.run(context.Background(), []string{"gen", "secrets", "--plaintext", "--out", out}); err != nil {
		t.Fatal(err)
	}
	ta.setContext(t, "lab", contexts.Context{})
	data, err := os.ReadFile(filepath.Join(out, "lab.json"))
	if err != nil {
		t.Fatal(err)
	}
	s, err := clustersecrets.Read(data, nil)
	if err != nil {
		t.Fatal(err)
	}
	if s.Cluster != "lab" || s.Flavor != "chalktest" {
		t.Errorf("the secrets of cluster %s of %s, want lab of chalktest", s.Cluster, s.Flavor)
	}
	if len(s.Materials) != len(secretstest.Declarations().Materials) || s.StoreVersion != 1 {
		t.Errorf("lab holds %d materials; store version %d", len(s.Materials), s.StoreVersion)
	}
	for _, want := range []string{
		"lab ca x509-ca, CN chalktest generated",
		"lab encryptionKey named-symmetric-key, 32 bytes generated",
	} {
		if !strings.Contains(strings.Join(strings.Fields(ta.stdout.String()), " "), want) {
			t.Errorf("stdout lacks %q:\n%s", want, ta.stdout)
		}
	}
	edge := filepath.Join(dir, "edge")
	os.Mkdir(edge, 0o755)
	ta.stdout.Reset()
	if err := ta.run(context.Background(), []string{"gen", "secrets", "--plaintext", "--file", path, "-c", "edge", "--out", edge}); err != nil {
		t.Fatal(err)
	}
	if want := "edge: the image edge-metal is not built yet; run chalkctl secrets sync --cluster edge once it is"; !strings.Contains(ta.stdout.String(), want) {
		t.Errorf("stdout lacks %q:\n%s", want, ta.stdout)
	}
}

// Without --cluster or a context, gen secrets generates the secrets of the only Cluster in the
// cluster files.
func TestGenSecretsOfTheOnlyCluster(t *testing.T) {
	ta := newTestApp(t)
	dir := t.TempDir()
	path := syncFleet(t, dir, syncCluster{"lab", "chalktest", [][2]string{{"cp", "node-metal"}}})
	writeDeclarations(t, filepath.Join(dir, "images", "node-metal"), secretstest.Declarations())
	out := filepath.Join(dir, "out")
	os.Mkdir(out, 0o755)
	if err := ta.run(context.Background(), []string{"gen", "secrets", "--plaintext", "--file", path, "--out", out}); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(out, "lab.json"))
	if err != nil {
		t.Fatal(err)
	}
	if s, err := clustersecrets.Read(data, nil); err != nil || s.Cluster != "lab" {
		t.Errorf("the secrets file: %v, of cluster %s, want lab", err, s.Cluster)
	}
}

// client new fails if the cluster files do not declare the context's cluster. It must not issue a
// client file for the cluster of the secrets instead.
func TestClientNewRefusesAnUndeclaredContextCluster(t *testing.T) {
	ta := newTestApp(t)
	ta.setContext(t, "db", contexts.Context{File: ta.fleetFile, Cluster: "db"})
	out := filepath.Join(ta.dir, "config")
	err := ta.run(context.Background(), []string{"client", "new", "--name", "alice", "--role", "reader", "--secrets", filepath.Join(ta.dir, "secrets.json"), "--out", out})
	if want := "Cluster db"; err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("client new with the context's cluster db = %v, want %q", err, want)
	}
	if _, err := os.Stat(out); err == nil {
		t.Error("client new wrote a client file")
	}
}

func TestGenSecretsWithoutFleetDocuments(t *testing.T) {
	ta := newTestApp(t)
	out := filepath.Join(t.TempDir(), "out")
	os.Mkdir(out, 0o755)
	if err := ta.run(context.Background(), []string{"gen", "secrets", "--cluster", "lab", "--plaintext", "--out", out}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(ta.stdout.String(), "the cluster files hold no Cluster lab; chalkctl secrets sync adds the materials its images declare") {
		t.Errorf("stdout = %q", ta.stdout)
	}
	data, _ := os.ReadFile(filepath.Join(out, "lab.json"))
	if s, err := clustersecrets.Read(data, nil); err != nil || len(s.Materials) != 0 {
		t.Errorf("the secrets file: %v, materials %d", err, len(s.Materials))
	}
}

// acmedbSecrets returns the secrets of the acmedb cluster db-a, without materials.
func acmedbSecrets(t *testing.T) clustersecrets.Secrets {
	t.Helper()
	s, err := clustersecrets.Generate("db-a", "acmedb", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// writePlainSecrets writes s as the plaintext secrets file dir/secrets.json and returns its path.
func writePlainSecrets(t *testing.T, dir string, s clustersecrets.Secrets) string {
	t.Helper()
	data, err := s.Encode()
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "secrets.json")
	writeFile(t, path, string(data))
	return path
}

// TestSecretsSync checks that secrets sync generates a declared material that the secrets file
// lacks and prints the new store version. If nothing changes, the file is not written.
func TestSecretsSync(t *testing.T) {
	ta := newTestApp(t)
	dir := t.TempDir()
	path := syncFleet(t, dir, syncCluster{"db-a", "acmedb", [][2]string{{"db", "acmedb-metal"}}})
	writeDeclarations(t, filepath.Join(dir, "images", "acmedb-metal"), acmedbDeclarations(false))
	s := acmedbSecrets(t)
	s.StoreVersion = 3
	secrets := writePlainSecrets(t, dir, s)
	args := []string{"secrets", "sync", "--file", path, "--secrets", secrets}
	if err := ta.run(context.Background(), args); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"db-a  clusterToken  random, 32 bytes  generated", "secrets.json: store version 3 → 4"} {
		if !strings.Contains(ta.stdout.String(), want) {
			t.Errorf("stdout lacks %q:\n%s", want, ta.stdout)
		}
	}
	synced := readSecretsAt(t, secrets)
	if token := synced.Materials["clusterToken"]; token == nil || len(token.Current.Value) != 32 || synced.StoreVersion != 4 {
		t.Fatalf("after the sync: clusterToken %v, store version %d", token, synced.StoreVersion)
	}
	before, _ := os.Stat(secrets)
	prev, _ := os.ReadFile(secrets + ".prev")
	ta.stdout.Reset()
	if err := ta.run(context.Background(), args); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(ta.stdout.String(), "secrets.json: nothing to change") {
		t.Errorf("stdout = %q", ta.stdout)
	}
	after, _ := os.Stat(secrets)
	prevAfter, _ := os.ReadFile(secrets + ".prev")
	if !after.ModTime().Equal(before.ModTime()) || string(prev) != string(prevAfter) {
		t.Error("a sync that changed nothing wrote the secrets file")
	}
}

// readSecretsAt reads the plaintext secrets file at path.
func readSecretsAt(t *testing.T, path string) clustersecrets.Secrets {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	s, err := clustersecrets.Read(data, nil)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestSecretsSyncRefusesPoolsThatDeclareDifferently(t *testing.T) {
	ta := newTestApp(t)
	dir := t.TempDir()
	path := syncFleet(t, dir, syncCluster{"lab", "acmedb", [][2]string{{"cp", "node-metal"}, {"gpu", "node-gpu"}}})
	writeDeclarations(t, filepath.Join(dir, "images", "node-metal"), acmedbDeclarations(false))
	writeDeclarations(t, filepath.Join(dir, "images", "node-gpu"), acmedbDeclarations(true))
	secrets := writePlainSecrets(t, dir, secretstest.Cluster(t, "other", time.Now()))
	err := ta.run(context.Background(), []string{"secrets", "sync", "--file", path, "--secrets", secrets})
	if err == nil || !strings.HasPrefix(err.Error(), "Cluster lab: the images of its pools declare different materials: cp node-metal sha256:") ||
		!strings.Contains(err.Error(), ", gpu node-gpu sha256:") || !strings.HasSuffix(err.Error(), "; every image of a cluster declares the same materials") {
		t.Errorf("err = %v", err)
	}
}

func TestSecretsPrune(t *testing.T) {
	ta := newTestApp(t)
	dir := t.TempDir()
	path := syncFleet(t, dir, syncCluster{"lab", "chalktest", [][2]string{{"cp", "node-metal"}}})
	writeDeclarations(t, filepath.Join(dir, "images", "node-metal"), secretstest.Declarations())
	s := secretstest.Cluster(t, "lab", time.Now())
	s.Materials["oldToken"] = &clustersecrets.Material{Type: materials.Random, Current: clustersecrets.Value{Value: []byte("an old token")}, Orphaned: true}
	secrets := writePlainSecrets(t, dir, s)
	if err := ta.run(context.Background(), []string{"secrets", "prune", "--file", path, "--secrets", secrets}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(ta.stdout.String(), "lab  oldToken  random  removed") {
		t.Errorf("stdout = %q", ta.stdout)
	}
	if pruned := readSecretsAt(t, secrets); pruned.Materials["oldToken"] != nil || len(pruned.Materials) != 6 {
		t.Error("the orphaned material was not removed, or another one was")
	}
}

// TestSecretsPruneKeepsWhatIsDeclaredAgain checks that prune keeps an orphaned material if the
// cluster's images declare it again. Deliveries still ask for a sync until one removes the mark.
func TestSecretsPruneKeepsWhatIsDeclaredAgain(t *testing.T) {
	ta := newTestApp(t)
	dir := t.TempDir()
	path := syncFleet(t, dir, syncCluster{"db-a", "acmedb", [][2]string{{"db", "acmedb-metal"}}})
	image := filepath.Join(dir, "images", "acmedb-metal")
	writeDeclarations(t, image, acmedbDeclarations(true))
	s := acmedbSecrets(t)
	secrets := writePlainSecrets(t, dir, s)
	args := func(cmd string) []string { return []string{"secrets", cmd, "--file", path, "--secrets", secrets} }
	if err := ta.run(context.Background(), args("sync")); err != nil {
		t.Fatal(err)
	}
	writeDeclarations(t, image, acmedbDeclarations(false))
	if err := ta.run(context.Background(), args("sync")); err != nil {
		t.Fatal(err)
	}
	writeDeclarations(t, image, acmedbDeclarations(true))
	synced := readSecretsAt(t, secrets)
	if m := synced.Materials["replicationCA"]; m == nil || !m.Orphaned {
		t.Fatalf("replicationCA after the second sync: %v", m)
	}
	if _, err := sdkmaterials.CheckDeclared(synced, "acmedb-metal", acmedbDeclarations(true)); err == nil || !strings.Contains(err.Error(), "replicationCA (x509-ca)") {
		t.Errorf("the preflight of a declared material marked orphaned: %v", err)
	}
	ta.stdout.Reset()
	if err := ta.run(context.Background(), args("prune")); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(ta.stdout.String(), "declared again") {
		t.Errorf("stdout = %q", ta.stdout)
	}
	if m := readSecretsAt(t, secrets).Materials["replicationCA"]; m == nil || m.Orphaned {
		t.Errorf("the prune removed replicationCA or kept it orphaned: %v", m)
	}
}

func TestSecretsPruneRefusesAClusterWithoutItsImages(t *testing.T) {
	ta := newTestApp(t)
	dir := t.TempDir()
	path := syncFleet(t, dir, syncCluster{"lab", "chalktest", [][2]string{{"cp", "node-metal"}}})
	secrets := writePlainSecrets(t, dir, secretstest.Cluster(t, "lab", time.Now()))
	err := ta.run(context.Background(), []string{"secrets", "prune", "--file", path, "--secrets", secrets})
	if err == nil || !strings.Contains(err.Error(), "the image node-metal is not built yet") {
		t.Errorf("err = %v", err)
	}
}

// TestSecretsSyncRefusesAnImageOfAnotherFlavor checks that sync refuses a pool's image whose flavor
// differs from its cluster's. It also refuses an image of a flavored cluster that has no
// secrets.json.
func TestSecretsSyncRefusesAnImageOfAnotherFlavor(t *testing.T) {
	ta := newTestApp(t)
	dir := t.TempDir()
	path := syncFleet(t, dir, syncCluster{"lab", "chalktest", [][2]string{{"cp", "node-metal"}}})
	image := filepath.Join(dir, "images", "node-metal")
	writeDeclarations(t, image, acmedbDeclarations(false))
	secrets := writePlainSecrets(t, dir, secretstest.Cluster(t, "lab", time.Now()))
	args := []string{"secrets", "sync", "--file", path, "--secrets", secrets}
	err := ta.run(context.Background(), args)
	want := "Cluster lab: the image node-metal of MachinePool cp carries the flavor acmedb, not chalktest; every image of a cluster carries the cluster's flavor"
	if err == nil || err.Error() != want {
		t.Errorf("err = %v, want %q", err, want)
	}
	writeDeclarations(t, image, secretstest.Declarations())
	if err := os.Remove(filepath.Join(image, materials.File)); err != nil {
		t.Fatal(err)
	}
	if err := ta.run(context.Background(), args); err == nil || !strings.Contains(err.Error(), "carries no secrets.json") {
		t.Errorf("an image of a flavored cluster without secrets.json: %v", err)
	}
}

// TestApplyStopsForAMissingMaterial checks that nothing is delivered to a node whose image declares
// a material that the secrets file lacks. The error refers to chalkctl secrets sync.
func TestApplyStopsForAMissingMaterial(t *testing.T) {
	ta := newTestApp(t)
	s, r := installedNode(t, ta, nil)
	data, _ := json.Marshal(acmedbDeclarations(false))
	sdktest.WriteContract(t, s, imagecontract.SecretsFile, string(data))
	addr := ta.startNode(t, s)
	err := ta.run(context.Background(), ta.args([]string{"config", "apply", "n1"}, addr))
	want := "cluster lab: the image test-metal@abababababab declares materials the secrets file lacks:\n  clusterToken (random). Generate them with chalkctl secrets sync --cluster lab; nothing was delivered"
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("err = %v, want %q", err, want)
	}
	if got := ta.remotes("ApplyConfig"); len(got) != 0 {
		t.Errorf("the node was sent %d deliveries", len(got))
	}
	for _, c := range r.calls {
		if strings.HasPrefix(c, "systemctl restart") {
			t.Errorf("the node ran %s", c)
		}
	}
}

// TestApplyWarnsOfChangedGenerationParameters checks that a delivery only warns if the declaration
// of a material changed after it was generated.
func TestApplyWarnsOfChangedGenerationParameters(t *testing.T) {
	ta := newTestApp(t)
	s, _ := installedNode(t, ta, nil)
	d := secretstest.Declarations()
	ca := d.Materials["ca"]
	ca.Subject = &materials.Subject{CommonName: "chalktest-ca"}
	d.Materials["ca"] = ca
	data, _ := json.Marshal(d)
	sdktest.WriteContract(t, s, imagecontract.SecretsFile, string(data))
	writeFile(t, filepath.Join(ta.dir, "images", "test-metal", materials.File), string(data))
	addr := ta.startNode(t, s)
	if err := ta.run(context.Background(), ta.args([]string{"config", "apply", "n1"}, addr)); err != nil {
		t.Fatal(err)
	}
	if want := "chalkctl: warning: cluster lab: material ca: generation parameters changed; rotate to adopt them"; !strings.Contains(ta.stderr.String(), want) {
		t.Errorf("stderr lacks %q:\n%s", want, ta.stderr)
	}
	if got := ta.remotes("ApplyConfig"); len(got) == 0 {
		t.Error("the node was sent no delivery")
	}
}

// TestEveryWriteMovesTheStoreVersion checks that every write of a rotation increases the store
// version.
func TestEveryWriteMovesTheStoreVersion(t *testing.T) {
	ta := newTestApp(t)
	file, err := ta.openSecrets(context.Background(), flavor.SecretsFlags{Path: filepath.Join(ta.dir, "secrets.json")}, changeFlags{})
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	store := &fileStore{a: ta.app, file: file}
	before := file.secrets.StoreVersion
	for i := 1; i <= 2; i++ {
		if err := store.update(context.Background(), sdkrotation.TransitionNone, func(s *clustersecrets.Secrets) error {
			if s.Rotation == nil {
				return s.BeginRotation(clustersecrets.Target{Cluster: "lab", Name: "encryptionKey"}, secretstest.Declarations(), time.Now())
			}
			return s.RecordApplied(time.Now())
		}); err != nil {
			t.Fatal(err)
		}
		if got := readSecretsAt(t, filepath.Join(ta.dir, "secrets.json")).StoreVersion; got != before+uint64(i) {
			t.Errorf("write %d: store version %d, want %d", i, got, before+uint64(i))
		}
	}
}

// TestSecretsSyncAcceptsPoolsThatDeclareAlike checks that the images of two pools count as
// declaring the same materials if their secrets.json files differ only in key order and whitespace.
func TestSecretsSyncAcceptsPoolsThatDeclareAlike(t *testing.T) {
	ta := newTestApp(t)
	dir := t.TempDir()
	path := syncFleet(t, dir, syncCluster{"db-a", "acmedb", [][2]string{{"cp", "node-metal"}, {"gpu", "node-gpu"}}})
	writeDeclarations(t, filepath.Join(dir, "images", "node-metal"), acmedbDeclarations(false))
	gpu := filepath.Join(dir, "images", "node-gpu")
	writeDeclarations(t, gpu, acmedbDeclarations(false))
	writeFile(t, filepath.Join(gpu, materials.File), `{
  "materials": {"clusterToken": {"bytes": 32, "type": "random"}},
  "flavor": "acmedb",
  "apiVersion": "`+materials.APIVersion+`"
}`)
	secrets := writePlainSecrets(t, dir, acmedbSecrets(t))
	if err := ta.run(context.Background(), []string{"secrets", "sync", "--file", path, "--secrets", secrets}); err != nil {
		t.Fatal(err)
	}
	if m := readSecretsAt(t, secrets).Materials["clusterToken"]; m == nil {
		t.Error("the sync generated no clusterToken")
	}
}

// TestSecretsSyncRefusesAnEmptySecretsJSON checks that sync refuses a flavored image with an empty
// secrets.json and marks nothing as orphaned. An empty file can only be a mistake.
func TestSecretsSyncRefusesAnEmptySecretsJSON(t *testing.T) {
	ta := newTestApp(t)
	dir := t.TempDir()
	path := syncFleet(t, dir, syncCluster{"lab", "chalktest", [][2]string{{"cp", "node-metal"}}})
	image := filepath.Join(dir, "images", "node-metal")
	writeDeclarations(t, image, secretstest.Declarations())
	writeFile(t, filepath.Join(image, materials.File), "")
	secrets := writePlainSecrets(t, dir, secretstest.Cluster(t, "lab", time.Now()))
	for _, cmd := range []string{"sync", "prune"} {
		err := ta.run(context.Background(), []string{"secrets", cmd, "--file", path, "--secrets", secrets})
		if err == nil || !strings.HasPrefix(err.Error(), "Cluster lab: the image node-metal: ") {
			t.Errorf("secrets %s with an empty secrets.json: %v", cmd, err)
		}
	}
	for name, m := range readSecretsAt(t, secrets).Materials {
		if m.Orphaned {
			t.Errorf("%s is marked orphaned", name)
		}
	}
}

// TestSecretsPruneRefusesAFlavorChange checks that prune removes nothing if the secrets file and
// the cluster files give the cluster different flavors. The images' declarations then do not apply
// to the materials in the file.
func TestSecretsPruneRefusesAFlavorChange(t *testing.T) {
	ta := newTestApp(t)
	dir := t.TempDir()
	path := syncFleet(t, dir, syncCluster{"lab", "acmedb", [][2]string{{"db", "acmedb-metal"}}})
	writeDeclarations(t, filepath.Join(dir, "images", "acmedb-metal"), acmedbDeclarations(false))
	s := secretstest.Cluster(t, "lab", time.Now())
	s.Materials["oldToken"] = &clustersecrets.Material{Type: materials.Random, Current: clustersecrets.Value{Value: []byte("an old token")}, Orphaned: true}
	secrets := writePlainSecrets(t, dir, s)
	for _, cmd := range []string{"sync", "prune"} {
		err := ta.run(context.Background(), []string{"secrets", cmd, "--file", path, "--secrets", secrets})
		want := "cluster lab: the secrets file holds it as a cluster of the flavor chalktest and the documents as one of the flavor acmedb; a cluster keeps its flavor"
		if err == nil || err.Error() != want {
			t.Errorf("secrets %s: err = %v, want %q", cmd, err, want)
		}
	}
	if readSecretsAt(t, secrets).Materials["oldToken"] == nil {
		t.Error("the prune removed oldToken")
	}
}

// TestCheckDeclaredRefusesAnEmptySecretsJSON checks that an image with an empty secrets.json is not
// delivered, while one without a secrets.json is.
func TestCheckDeclaredRefusesAnEmptySecretsJSON(t *testing.T) {
	ta := newTestApp(t)
	c := &cluster{name: "lab"}
	ta.app.declaredWarned = &warnedOnce{}
	if err := ta.app.checkDeclared(c, &ta.secrets, "test-metal", sdk.Contract{Secrets: []byte{}}); err == nil || !strings.HasPrefix(err.Error(), "the image test-metal: parse secrets.json: ") {
		t.Errorf("an empty secrets.json: %v", err)
	}
	if err := ta.app.checkDeclared(c, &ta.secrets, "test-metal", sdk.Contract{}); err != nil {
		t.Errorf("an image without secrets.json: %v", err)
	}
}

// TestSecretsPruneRefusesAClusterWithoutPools checks that prune refuses a cluster without a
// MachinePool. No image would say what the cluster declares, so every orphaned material would be
// removed.
func TestSecretsPruneRefusesAClusterWithoutPools(t *testing.T) {
	ta := newTestApp(t)
	dir := t.TempDir()
	path := syncFleet(t, dir, syncCluster{"lab", "chalktest", nil})
	s := secretstest.Cluster(t, "lab", time.Now())
	s.Materials["oldToken"] = &clustersecrets.Material{Type: materials.Random, Current: clustersecrets.Value{Value: []byte("an old token")}, Orphaned: true}
	secrets := writePlainSecrets(t, dir, s)
	err := ta.run(context.Background(), []string{"secrets", "prune", "--file", path, "--secrets", secrets})
	if err == nil || !strings.Contains(err.Error(), "Cluster lab: no MachinePool names an image of it") {
		t.Errorf("err = %v", err)
	}
	if readSecretsAt(t, secrets).Materials["oldToken"] == nil {
		t.Error("the prune removed oldToken")
	}
}

// TestCheckDeclaredWarnsOnceFromParallelDeliveries runs the materials check of one image from
// concurrent deliveries, like an unordered config apply. Each warning must be printed only once.
func TestCheckDeclaredWarnsOnceFromParallelDeliveries(t *testing.T) {
	ta := newTestApp(t)
	d := secretstest.Declarations()
	ca := d.Materials["ca"]
	ca.Lifetime = "20y"
	d.Materials["ca"] = ca
	data, _ := json.Marshal(d)
	ct := sdk.Contract{Secrets: data}
	c := &cluster{name: "lab"}
	ta.app.declaredWarned = &warnedOnce{} // as each command's
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			if err := ta.app.checkDeclared(c, &ta.secrets, "test-metal", ct); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if n := strings.Count(ta.stderr.String(), "generation parameters changed"); n != 1 {
		t.Errorf("%d warnings, want 1:\n%s", n, ta.stderr)
	}
}

// TestSecretsSyncMovesToPostQuantumKeys checks that a file is not encrypted again to a legacy
// recipient that it records. With --recipient it is encrypted to a post-quantum one, even if
// nothing else changes. A warning says that a legacy identity decrypted the file.
func TestSecretsSyncMovesToPostQuantumKeys(t *testing.T) {
	ta := newTestApp(t)
	//lint:ignore SA1019 the test needs a file encrypted to a legacy X25519 key
	legacy, _ := age.GenerateX25519Identity()
	pq, _ := age.GenerateHybridIdentity()
	keys := filepath.Join(ta.dir, ".config", "sops", "age", "keys.txt")
	writeFile(t, keys, legacy.String()+"\n"+pq.String()+"\n")
	dir := t.TempDir()
	path := syncFleet(t, dir, syncCluster{"db-a", "acmedb", [][2]string{{"db", "acmedb-metal"}}})
	d := acmedbDeclarations(false)
	writeDeclarations(t, filepath.Join(dir, "images", "acmedb-metal"), d)
	s := acmedbSecrets(t)
	if _, err := s.Sync(d, time.Now()); err != nil {
		t.Fatal(err)
	}
	s.Recipients = []string{legacy.Recipient().String()}
	data, err := s.Encrypt(legacy.Recipient())
	if err != nil {
		t.Fatal(err)
	}
	secrets := filepath.Join(dir, "db-a.age")
	writeFile(t, secrets, string(data))
	args := []string{"secrets", "sync", "--file", path, "--secrets", secrets}

	err = ta.run(context.Background(), args)
	if err == nil || !strings.Contains(err.Error(), "X25519") || !strings.Contains(err.Error(), "--recipient") {
		t.Fatalf("err = %v, want a refusal of the X25519 recipient", err)
	}
	if got, _ := os.ReadFile(secrets); !bytes.Equal(got, data) {
		t.Fatal("the refused sync wrote the secrets file")
	}

	ta.stderr.Reset()
	if err := ta.run(context.Background(), append(args, "--recipient", pq.Recipient().String())); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(ta.stderr.String(), keys+": decrypted with an X25519 identity") {
		t.Errorf("stderr lacks the legacy identity's warning:\n%s", ta.stderr)
	}
	moved, _ := os.ReadFile(secrets)
	if _, err := clustersecrets.Read(moved, only(legacy)); err == nil {
		t.Error("the legacy identity still decrypts the moved file")
	}
	read, err := clustersecrets.Read(moved, only(pq))
	if err != nil || !slices.Equal(read.Recipients, []string{pq.Recipient().String()}) {
		t.Errorf("the moved file: %v, recipients %v", err, read.Recipients)
	}
}

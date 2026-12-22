package ociimage_test

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/random"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/static"
	"github.com/google/go-containerregistry/pkg/v1/types"

	"github.com/chalkos-dev/chalkos/pkg/image"
	"github.com/chalkos-dev/chalkos/pkg/image/imagetest"
	"github.com/chalkos-dev/chalkos/pkg/ociimage"
	"github.com/chalkos-dev/chalkos/pkg/ociimage/ocitest"
)

// nodeImage is a test image for a node on metal.
var nodeImage = imagetest.Image{Name: "node-metal", Platform: "metal", Seed: "1"}

// smallBlobs returns blobs of a few bytes for the five layers of a small test image. They are new
// on each call, so a test may replace one before calling ociimage.BuildDisk.
func smallBlobs(t *testing.T) (store, hashTree, uki, bootLoader, contract ociimage.Blob) {
	t.Helper()
	c := ocitest.Contract()
	tar, err := c.Tar()
	if err != nil {
		t.Fatal(err)
	}
	return ociimage.BytesBlob(ociimage.StoreType, []byte("store")),
		ociimage.BytesBlob(ociimage.HashTreeType, []byte("hash tree")),
		ociimage.BytesBlob(ociimage.UKIType, []byte("uki")),
		ociimage.BytesBlob(ociimage.BootLoaderType, []byte("boot loader")),
		ociimage.BytesBlob(ociimage.ContractType, tar)
}

// TestWriteLayout writes the layout of an image directory. It must have one manifest of the chalkos
// artifact type. The header describes the image, and the layers are the store data that the root
// hash covers, the hash tree, the UKI, the boot loader and the contract.
func TestWriteLayout(t *testing.T) {
	dir := t.TempDir()
	in := filepath.Join(dir, "in")
	root := imagetest.WriteDir(t, in, nodeImage)
	out := filepath.Join(dir, "out")
	d := ocitest.Layout(t, in, out)
	img := ocitest.ReadLayout(t, out).Root
	if got, err := img.Digest(); err != nil || got != d {
		t.Errorf("the layout's manifest is %s, %v; WriteLayout returned %s", got, err, d)
	}
	h, err := ociimage.ReadHeader(img)
	want := ociimage.Header{ImageID: "chalkos", RootHash: hex.EncodeToString(root), Architecture: "x86-64", Platform: "metal", Revision: "abc123", Tag: "v1"}
	if err != nil || h != want {
		t.Errorf("header = %+v, %v; want %+v", h, err, want)
	}
	m, err := img.Manifest()
	if err != nil {
		t.Fatal(err)
	}
	var got []types.MediaType
	for _, l := range m.Layers {
		got = append(got, l.MediaType)
	}
	wantTypes := []types.MediaType{ociimage.StoreType, ociimage.HashTreeType, ociimage.UKIType, ociimage.BootLoaderType, ociimage.ContractType}
	if m.ArtifactType != ociimage.ArtifactType || m.Config.MediaType != ociimage.HeaderType || !slices.Equal(got, wantTypes) {
		t.Errorf("manifest = %s, %s, %v", m.ArtifactType, m.Config.MediaType, got)
	}
	parts, err := image.ReadPartitions(filepath.Join(in, "repart-output.json"))
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.Open(filepath.Join(in, "chalkos.raw"))
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	store, err := image.ReadStore(raw, parts)
	if err != nil {
		t.Fatal(err)
	}
	if want, _, _ := v1.SHA256(io.NewSectionReader(store.Data, 0, store.Data.Size())); m.Layers[0].Digest != want {
		t.Errorf("the store layer is %s, not the store data's %s", m.Layers[0].Digest, want)
	}
	c, err := ociimage.ReadContract(img)
	wantContract, _ := ociimage.ReadContractDir(in)
	if err != nil || !reflect.DeepEqual(c, wantContract) {
		t.Errorf("contract = %+v, %v; want %+v", c, err, wantContract)
	}
}

// TestWriteLayoutIsReproducible checks that writing the layout of an image directory twice gives
// the same result, as a Nix build requires.
func TestWriteLayoutIsReproducible(t *testing.T) {
	dir := t.TempDir()
	in := filepath.Join(dir, "in")
	imagetest.WriteDir(t, in, nodeImage)
	a, b := filepath.Join(dir, "a"), filepath.Join(dir, "b")
	if da, db := ocitest.Layout(t, in, a), ocitest.Layout(t, in, b); da != db {
		t.Errorf("manifests %s and %s differ", da, db)
	}
	for _, f := range []string{"index.json", "oci-layout"} {
		x, _ := os.ReadFile(filepath.Join(a, f))
		y, _ := os.ReadFile(filepath.Join(b, f))
		if !bytes.Equal(x, y) {
			t.Errorf("%s differs: %s and %s", f, x, y)
		}
	}
}

// TestWriteLayoutNeedsANewDirectory refuses an output that already exists or whose parent does not
// exist, and leaves nothing behind.
func TestWriteLayoutNeedsANewDirectory(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "exists"), 0o755); err != nil {
		t.Fatal(err)
	}
	for out, want := range map[string]string{
		filepath.Join(dir, "exists"):         "exists",
		filepath.Join(dir, "missing", "out"): "no such file or directory",
	} {
		if _, err := ociimage.WriteLayout(context.Background(), ocitest.Manifests(t, ocitest.Image(t, ocitest.Header(), ocitest.Contract())), out); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("WriteLayout(%s) = %v, want %q", out, err, want)
		}
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 1 {
		t.Errorf("the directory holds %v, want exists alone", entries)
	}
}

// TestContractTar checks that a contract is written as a tar of regular files in name order, with
// owner 0:0 and the epoch as modification time, and that it reads back.
func TestContractTar(t *testing.T) {
	c := ociimage.Contract{
		Metadata:    []byte(`{"schemaVersion": 0}`),
		Schemas:     map[string][]byte{"b.json": []byte("b"), "a.json": []byte("a")},
		Definitions: map[string][]byte{"00-esp.conf": []byte("esp")},
		FlavorFacts: []byte("{}"),
		Secrets:     []byte(`{"apiVersion": "secrets.chalkos.dev/v1alpha1"}`),
	}
	data, err := c.Tar()
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	tr := tar.NewReader(bytes.NewReader(data))
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		names = append(names, h.Name)
		if h.Typeflag != tar.TypeReg || h.Mode != 0o644 || h.Uid != 0 || h.Gid != 0 || !h.ModTime.Equal(time.Unix(0, 0)) {
			t.Errorf("%s: %+v", h.Name, h)
		}
	}
	if want := []string{"flavor-facts.json", "metadata.json", "repart.d/00-esp.conf", "schemas/a.json", "schemas/b.json", "secrets.json"}; !slices.Equal(names, want) {
		t.Errorf("names = %v, want %v", names, want)
	}
	if got, err := ociimage.ParseContract(bytes.NewReader(data)); err != nil || !reflect.DeepEqual(got, c) {
		t.Errorf("ParseContract = %+v, %v", got, err)
	}
	// A contract without material declarations is valid and has no secrets.json.
	c.Secrets = nil
	if data, err = c.Tar(); err != nil {
		t.Fatal(err)
	}
	if got, err := ociimage.ParseContract(bytes.NewReader(data)); err != nil || !reflect.DeepEqual(got, c) {
		t.Errorf("ParseContract without secrets.json = %+v, %v", got, err)
	}
	// An empty secrets.json is kept, so that it differs from a missing one. The preflight refuses
	// it.
	c.Secrets = []byte{}
	if data, err = c.Tar(); err != nil {
		t.Fatal(err)
	}
	if got, err := ociimage.ParseContract(bytes.NewReader(data)); err != nil || got.Secrets == nil || !reflect.DeepEqual(got, c) {
		t.Errorf("ParseContract with an empty secrets.json = %+v, %v", got, err)
	}
}

// TestReadContractDirReadsSecrets reads the material declarations from an image directory that has
// them, and none from one without.
func TestReadContractDirReadsSecrets(t *testing.T) {
	dir := t.TempDir()
	imagetest.WriteDir(t, dir, nodeImage)
	c, err := ociimage.ReadContractDir(dir)
	if err != nil || c.Secrets != nil {
		t.Fatalf("ReadContractDir = %v, secrets %q", err, c.Secrets)
	}
	declarations := []byte(`{"apiVersion": "secrets.chalkos.dev/v1alpha1", "flavor": "chalktest"}`)
	if err := os.WriteFile(filepath.Join(dir, "secrets.json"), declarations, 0o644); err != nil {
		t.Fatal(err)
	}
	if c, err = ociimage.ReadContractDir(dir); err != nil || string(c.Secrets) != string(declarations) {
		t.Errorf("ReadContractDir = %v, secrets %q", err, c.Secrets)
	}
	if err := os.WriteFile(filepath.Join(dir, "secrets.json"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if c, err = ociimage.ReadContractDir(dir); err != nil || c.Secrets == nil || len(c.Secrets) != 0 {
		t.Errorf("ReadContractDir of an empty secrets.json = %v, secrets %#v", err, c.Secrets)
	}
}

// A contract's orchestration.json and hooks.json are written to its layer and read back from it.
func TestContractOrchestration(t *testing.T) {
	c := ociimage.Contract{
		Metadata:      []byte(`{"schemaVersion": 0}`),
		Schemas:       map[string][]byte{"a.json": []byte("a")},
		Definitions:   map[string][]byte{"00-esp.conf": []byte("esp")},
		Orchestration: []byte(`{"flavor": "acmedb"}`),
		Hooks:         []byte(`{"hooks": {}}`),
	}
	data, err := c.Tar()
	if err != nil {
		t.Fatal(err)
	}
	if got, err := ociimage.ParseContract(bytes.NewReader(data)); err != nil || !reflect.DeepEqual(got, c) {
		t.Errorf("ParseContract = %+v, %v", got, err)
	}
	dir := t.TempDir()
	for name, data := range map[string][]byte{"metadata.json": c.Metadata, "schemas/a.json": []byte("a"), "repart.d/00-esp.conf": []byte("esp"), "hooks.json": c.Hooks} {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, name)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	got, err := ociimage.ReadContractDir(dir)
	if err != nil || string(got.Hooks) != string(c.Hooks) || got.Orchestration != nil {
		t.Errorf("ReadContractDir = %+v, %v", got, err)
	}
}

// TestParseContract checks that directories and files outside the contract are skipped, and that a
// link and a contract without metadata.json are refused.
func TestParseContract(t *testing.T) {
	tarOf := func(entries ...*tar.Header) []byte {
		var buf bytes.Buffer
		w := tar.NewWriter(&buf)
		for _, h := range entries {
			if err := w.WriteHeader(h); err != nil {
				t.Fatal(err)
			}
			w.Write(bytes.Repeat([]byte("x"), int(h.Size)))
		}
		w.Close()
		return buf.Bytes()
	}
	reg := func(name string) *tar.Header {
		return &tar.Header{Typeflag: tar.TypeReg, Name: name, Mode: 0o644, Size: 1}
	}
	valid := []*tar.Header{reg("metadata.json"), reg("schemas/a.json"), reg("repart.d/00-esp.conf")}
	c, err := ociimage.ParseContract(bytes.NewReader(tarOf(append(valid, &tar.Header{Typeflag: tar.TypeDir, Name: "notes/", Mode: 0o755}, reg("notes/later.txt"))...)))
	if err != nil || len(c.Schemas) != 1 || len(c.Definitions) != 1 {
		t.Errorf("ParseContract = %+v, %v", c, err)
	}
	for name, entries := range map[string][]*tar.Header{
		"is no regular file":            append(valid, &tar.Header{Typeflag: tar.TypeSymlink, Name: "schemas/b.json", Linkname: "/etc/passwd"}),
		"the contract has no metadata":  valid[1:],
		"holds metadata.json twice":     append(valid, reg("metadata.json")),
		"holds hooks.json twice":        append(valid, reg("hooks.json"), reg("hooks.json")),
		"holds secrets.json twice":      append(valid, reg("secrets.json"), reg("secrets.json")),
		"holds flavor-facts.json twice": append(valid, reg("flavor-facts.json"), reg("flavor-facts.json")),
	} {
		if _, err := ociimage.ParseContract(bytes.NewReader(tarOf(entries...))); err == nil || !strings.Contains(err.Error(), name) {
			t.Errorf("ParseContract = %v, want %q", err, name)
		}
	}
}

// TestFromDirectoryRefuses refuses an image directory whose metadata.json has a different root hash
// or platform than its raw image. It also refuses one whose UKI has no image name, such as the
// installer's.
func TestFromDirectoryRefuses(t *testing.T) {
	metal := nodeImage
	noName := imagetest.Image{Platform: "metal", Seed: "1"}
	for want, tc := range map[string]struct {
		img, contract imagetest.Image
		root          []byte
	}{
		`metadata.json names the root hash "cdcd`:                                   {metal, metal, bytes.Repeat([]byte{0xcd}, 32)},
		`metadata.json names the platform "kvm", but the image's UKI names "metal"`: {metal, imagetest.Image{Name: "node-kvm", Platform: "kvm"}, nil},
		"names no image name": {noName, noName, nil},
	} {
		in := t.TempDir()
		root := imagetest.Write(t, in, tc.img)
		if tc.root != nil {
			root = tc.root
		}
		imagetest.WriteContract(t, in, tc.contract, root)
		if _, _, err := ociimage.FromDirectory(context.Background(), in); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("FromDirectory = %v, want %q", err, want)
		}
	}
}

// TestWriteLayoutStopsOnCtxCancellation checks that no layout is written if ctx has already ended,
// and that nothing is left behind.
func TestWriteLayoutStopsOnCtxCancellation(t *testing.T) {
	dir := t.TempDir()
	out := filepath.Join(dir, "out")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := ociimage.WriteLayout(ctx, ocitest.Manifests(t, ocitest.Image(t, ocitest.Header(), ocitest.Contract())), out); err == nil || !errors.Is(err, context.Canceled) {
		t.Errorf("WriteLayout = %v, want context.Canceled", err)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Errorf("the directory holds %v, want nothing left behind", entries)
	}
}

// TestWriteLayoutRefusesALayerWhoseContentDoesNotMatchItsDigest checks that writing fails and
// leaves nothing behind if a blob's Open returns content that does not match its Digest and Size.
func TestWriteLayoutRefusesALayerWhoseContentDoesNotMatchItsDigest(t *testing.T) {
	store, hashTree, uki, bootLoader, contract := smallBlobs(t)
	store.Open = func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader([]byte("STORE"))), nil }
	img, err := ociimage.BuildDisk(ocitest.Header(), nil, store, hashTree, uki, bootLoader, contract)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	out := filepath.Join(dir, "out")
	if _, err := ociimage.WriteLayout(context.Background(), ocitest.Manifests(t, img), out); err == nil {
		t.Error("WriteLayout = nil error, want a digest mismatch")
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Errorf("the directory holds %v, want nothing left behind", entries)
	}
}

// TestReadLayoutRefusesACorruptBlob refuses a layout with a manifest, config or contract blob that
// does not match its digest. The contract differs in one letter of the image ID in metadata.json,
// which a tar reader would not notice.
func TestReadLayoutRefusesACorruptBlob(t *testing.T) {
	for _, which := range []string{"manifest", "config", "contract"} {
		t.Run(which, func(t *testing.T) {
			dir := t.TempDir()
			in := filepath.Join(dir, "in")
			imagetest.WriteDir(t, in, nodeImage)
			out := filepath.Join(dir, "out")
			target := ocitest.Layout(t, in, out)
			if which != "manifest" {
				ms := ocitest.ReadLayout(t, out)
				m, err := ms.Root.Manifest()
				if err != nil {
					t.Fatal(err)
				}
				target = m.Config.Digest
				if which == "contract" {
					target = ms.ContractDigest
				}
			}
			path := filepath.Join(out, "blobs", target.Algorithm, target.Hex)
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			at := len(data) - 1
			if which == "contract" {
				// The first entry in the tar is metadata.json. Its content starts at 512 with
				// {"schemaVersion": 0, "id": "chalkos", and the c of chalkos is 28 bytes in.
				at = 512 + 28
			}
			data[at] ^= 1
			if err := os.WriteFile(path, data, 0o644); err != nil {
				t.Fatal(err)
			}
			if _, err := ociimage.ReadLayout(context.Background(), out); err == nil {
				t.Errorf("ReadLayout with a corrupt %s = nil error", which)
			}
		})
	}
}

// TestReadContractRefusesATamperedBlob serves a chalkos image through a proxy that flips the last
// byte of the contract layer, and checks that ReadContract notices. go-containerregistry verifies a
// remote blob's digest only at the end of the stream, which archive/tar's reader does not reach on
// its own.
func TestReadContractRefusesATamperedBlob(t *testing.T) {
	img := ocitest.Image(t, ocitest.Header(), ocitest.Contract())
	l, err := ociimage.Layer(img, ociimage.ContractType)
	if err != nil {
		t.Fatal(err)
	}
	contractDigest, err := l.Digest()
	if err != nil {
		t.Fatal(err)
	}
	blob, err := l.Compressed()
	if err != nil {
		t.Fatal(err)
	}
	tampered, err := io.ReadAll(blob)
	if err != nil {
		t.Fatal(err)
	}
	tampered[len(tampered)-1] ^= 1
	host := ocitest.RegistryWith(t, func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/blobs/"+contractDigest.String()) {
			w.Write(tampered)
			return true
		}
		return false
	})
	ref, err := name.ParseReference(host + "/x:v1")
	if err != nil {
		t.Fatal(err)
	}
	if err := remote.Write(ref, img); err != nil {
		t.Fatal(err)
	}
	ri, err := remote.Image(ref)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ociimage.ReadContract(ri); err == nil {
		t.Error("ReadContract over a tampered blob = nil error, want a digest mismatch")
	}
}

// TestReadContractRefusesAnOversizedLayer refuses a contract layer above the size limit, based on
// its descriptor's size, before reading it.
func TestReadContractRefusesAnOversizedLayer(t *testing.T) {
	store, hashTree, uki, bootLoader, _ := smallBlobs(t)
	big := ociimage.BytesBlob(ociimage.ContractType, bytes.Repeat([]byte("x"), 16<<20+1))
	img, err := ociimage.BuildDisk(ocitest.Header(), nil, store, hashTree, uki, bootLoader, big)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ociimage.ReadContract(img); err == nil || !strings.Contains(err.Error(), "more than") {
		t.Errorf("ReadContract = %v", err)
	}
}

// TestReadHeaderRefusesANonChalkosImage refuses a manifest with another artifact type.
func TestReadHeaderRefusesANonChalkosImage(t *testing.T) {
	img, err := random.Image(1024, 1)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ociimage.ReadHeader(img); err == nil || !strings.Contains(err.Error(), `its artifact type is "" and its config's media type`) {
		t.Errorf("ReadHeader = %v", err)
	}
}

// TestReplaceRefusesExtraLayers refuses a manifest with a layer other than the five known ones.
func TestReplaceRefusesExtraLayers(t *testing.T) {
	img, err := mutate.AppendLayers(ocitest.Image(t, ocitest.Header(), ocitest.Contract()), static.NewLayer([]byte("extra"), "application/vnd.chalkos.image.extra.v1"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ociimage.Replace(img); err == nil || !strings.Contains(err.Error(), "layers") {
		t.Errorf("Replace = %v", err)
	}
}

// TestBuildRefusesDuplicateLayerDigests refuses two layers with the same digest, even if their
// media types differ.
func TestBuildRefusesDuplicateLayerDigests(t *testing.T) {
	store, _, uki, bootLoader, contract := smallBlobs(t)
	dup := ociimage.BytesBlob(ociimage.HashTreeType, []byte("store"))
	if _, err := ociimage.BuildDisk(ocitest.Header(), nil, store, dup, uki, bootLoader, contract); err == nil || !strings.Contains(err.Error(), "digest") {
		t.Errorf("Build = %v", err)
	}
}

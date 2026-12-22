// Package ocitest serves OCI registries from memory and builds small chalkos images for tests.
package ocitest

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/registry"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/random"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/types"

	"github.com/chalkos-dev/chalkos/pkg/clientfile"
	"github.com/chalkos-dev/chalkos/pkg/image/imagetest"
	"github.com/chalkos-dev/chalkos/pkg/ociimage"
	"github.com/chalkos-dev/chalkos/pkg/pki"
	"github.com/chalkos-dev/chalkos/pkg/schema"
)

// Registry serves an empty in-memory registry until the test ends and returns its host,
// 127.0.0.1:<port>. go-containerregistry uses plain HTTP for it because the address is loopback.
func Registry(t testing.TB) string {
	return RegistryWith(t, nil)
}

// RegistryWith is like Registry, but passes each request to intercept first. If intercept returns
// true, it has handled the request. A nil intercept handles none.
func RegistryWith(t testing.TB, intercept func(w http.ResponseWriter, r *http.Request) bool) string {
	t.Helper()
	return serve(t, registry.New(registry.Logger(log.New(io.Discard, "", 0))), intercept)
}

// serve serves reg until the test ends and returns its host. It passes each request to intercept
// first, as in RegistryWith.
func serve(t testing.TB, reg http.Handler, intercept func(w http.ResponseWriter, r *http.Request) bool) string {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if intercept == nil || !intercept(w, r) {
			reg.ServeHTTP(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return strings.TrimPrefix(srv.URL, "http://")
}

// ReferrersRegistry is like Registry, but has the OCI referrers API, as distribution 3 does.
// Registry does not have it, like GHCR, so a referrer pushed there is listed in the sha256-<digest>
// fallback tag.
func ReferrersRegistry(t testing.TB) string {
	return ReferrersRegistryWith(t, nil)
}

// ReferrersRegistryWith is like ReferrersRegistry, but passes each request to intercept first, as
// in RegistryWith.
func ReferrersRegistryWith(t testing.TB, intercept func(w http.ResponseWriter, r *http.Request) bool) string {
	t.Helper()
	reg := registry.New(registry.Logger(log.New(io.Discard, "", 0)), registry.WithReferrersSupport(true))
	return serve(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || !strings.Contains(r.URL.Path, "/referrers/") {
			reg.ServeHTTP(w, r)
			return
		}
		serveReferrers(w, r, reg)
	}), intercept)
}

// serveReferrers answers a referrers request according to the distribution spec.
// go-containerregistry's registry always uses a referrer's config media type as its artifact type.
// The spec requires the manifest's artifact type, and the config media type only if the manifest
// has none.
func serveReferrers(w http.ResponseWriter, r *http.Request, reg http.Handler) {
	rec := httptest.NewRecorder()
	reg.ServeHTTP(rec, r)
	var idx v1.IndexManifest
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &idx) != nil {
		copyResponse(w, rec)
		return
	}
	repo, _, _ := strings.Cut(r.URL.Path, "/referrers/")
	for i, d := range idx.Manifests {
		get := httptest.NewRequestWithContext(r.Context(), http.MethodGet, repo+"/manifests/"+d.Digest.String(), nil)
		m := httptest.NewRecorder()
		reg.ServeHTTP(m, get)
		var manifest v1.Manifest
		if m.Code == http.StatusOK && json.Unmarshal(m.Body.Bytes(), &manifest) == nil && manifest.ArtifactType != "" {
			idx.Manifests[i].ArtifactType = manifest.ArtifactType
		}
	}
	data, err := json.Marshal(idx)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", string(types.OCIImageIndex))
	w.Write(data)
}

// copyResponse writes the recorded response rec to w.
func copyResponse(w http.ResponseWriter, rec *httptest.ResponseRecorder) {
	for k, v := range rec.Header() {
		w.Header()[k] = v
	}
	w.WriteHeader(rec.Code)
	w.Write(rec.Body.Bytes())
}

// Registries returns the hosts of a registry with the referrers API and one without, keyed by a
// name for subtests.
func Registries(t testing.TB) map[string]string {
	t.Helper()
	return map[string]string{"referrers API": ReferrersRegistry(t), "fallback tag": Registry(t)}
}

// RegistryKinds contains ReferrersRegistryWith and RegistryWith under the same names as Registries.
// It is for tests that watch the requests to both kinds of registry.
var RegistryKinds = map[string]func(testing.TB, func(http.ResponseWriter, *http.Request) bool) string{
	"referrers API": ReferrersRegistryWith, "fallback tag": RegistryWith,
}

// CountingRegistry is like Registry and also counts the manifest requests it answers.
func CountingRegistry(t testing.TB) (string, *atomic.Int64) {
	t.Helper()
	var manifests atomic.Int64
	host := RegistryWith(t, func(_ http.ResponseWriter, r *http.Request) bool {
		if strings.Contains(r.URL.Path, "/manifests/") {
			manifests.Add(1)
		}
		return false
	})
	return host, &manifests
}

// ServedBlobs is like Registry and also records the digest of each blob it serves.
func ServedBlobs(t testing.TB) (string, *sync.Map) {
	t.Helper()
	var served sync.Map
	host := RegistryWith(t, func(_ http.ResponseWriter, r *http.Request) bool {
		if _, digest, ok := strings.Cut(r.URL.Path, "/blobs/"); ok && r.Method == http.MethodGet {
			served.Store(digest, true)
		}
		return false
	})
	return host, &served
}

// CA returns a new CA for a test's registries and their clients.
func CA(t testing.TB) pki.CertKey {
	t.Helper()
	ca, err := pki.NewCA("ocitest CA", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	return ca
}

// ClientCertificate returns a new client certificate issued by ca.
func ClientCertificate(t testing.TB, ca pki.CertKey) *tls.Certificate {
	t.Helper()
	return leaf(t, ca, pki.Leaf{CommonName: "ocitest client", Client: true})
}

// leaf returns a new certificate issued by ca, in the form TLS presents it.
func leaf(t testing.TB, ca pki.CertKey, l pki.Leaf) *tls.Certificate {
	t.Helper()
	ck, err := pki.IssueLeaf(ca, l, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	cert, err := tls.X509KeyPair([]byte(ck.Certificate), []byte(ck.Key))
	if err != nil {
		t.Fatal(err)
	}
	return &cert
}

// ClusterCAFiles creates a cluster CA for the cluster lab, for use with TLSRegistry. It writes the
// CA's certificate as PEM to dir/cluster-ca.pem, and an admin client file issued by it to
// dir/admin.json, in the format of chalkctl client new. It returns the CA and the two paths.
func ClusterCAFiles(t testing.TB, dir string) (ca pki.CertKey, caFile, clientFile string) {
	t.Helper()
	ca, err := pki.NewClusterCA("lab", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	c, err := clientfile.New("admin", pki.RoleAdmin, ca, ca.Certificate, "lab", time.Hour, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	data, err := c.Encode()
	if err != nil {
		t.Fatal(err)
	}
	caFile, clientFile = filepath.Join(dir, "cluster-ca.pem"), filepath.Join(dir, "admin.json")
	if err := os.WriteFile(caFile, []byte(ca.Certificate), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(clientFile, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return ca, caFile, clientFile
}

// TLSRegistry serves the registry at host, from Registry, over TLS. Its certificate is issued by ca
// for 127.0.0.1 and ::1. Like the chalkos-k8s cluster registry, it only answers clients that
// present a certificate issued by ca. It returns its own host, a pool with ca to verify it, and a
// map whose keys are the common names of the client certificates it has served.
func TLSRegistry(t testing.TB, ca pki.CertKey, host string) (string, *x509.CertPool, *sync.Map) {
	t.Helper()
	return TLSRegistryOn(t, ca, host, "127.0.0.1:0")
}

// TLSRegistryOn is like TLSRegistry but listens on the address listen. For example, [::1]:0 gives a
// host with an IPv6 literal, [::1]:<port>. It skips the test if it cannot listen there.
func TLSRegistryOn(t testing.TB, ca pki.CertKey, host, listen string) (string, *x509.CertPool, *sync.Map) {
	t.Helper()
	l, err := net.Listen("tcp", listen)
	if err != nil {
		t.Skipf("listen on %s: %v", listen, err)
	}
	pool, err := pki.BundlePool(ca.Certificate)
	if err != nil {
		t.Fatal(err)
	}
	var clients sync.Map
	proxy := httputil.NewSingleHostReverseProxy(&url.URL{Scheme: "http", Host: host})
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		clients.Store(r.TLS.PeerCertificates[0].Subject.CommonName, true)
		proxy.ServeHTTP(w, r)
	}))
	srv.Listener.Close()
	srv.Listener = l
	srv.TLS = &tls.Config{
		MinVersion:   tls.VersionTLS12,
		Certificates: []tls.Certificate{*leaf(t, ca, pki.Leaf{CommonName: "ocitest registry", IPs: []net.IP{net.IPv4(127, 0, 0, 1), net.IPv6loopback}, Server: true})},
		ClientAuth:   tls.RequireAndVerifyClientCert,
		ClientCAs:    pool,
	}
	srv.StartTLS()
	t.Cleanup(srv.Close)
	return strings.TrimPrefix(srv.URL, "https://"), pool, &clients
}

// Header returns the header of a small test image. It is new on each call, so a test may change it.
func Header() ociimage.Header {
	return ociimage.Header{ImageID: "chalkos", RootHash: strings.Repeat("ab", 32), Architecture: "x86-64", Platform: "metal"}
}

// Metadata returns the metadata.json of an image with the given name and header, as an image's
// build writes it.
func Metadata(imageName string, h ociimage.Header) []byte {
	data, err := json.Marshal(schema.Metadata{ID: h.ImageID, Name: imageName, Platform: h.Platform, RootHash: h.RootHash, Revision: h.Revision, Tag: h.Tag})
	if err != nil {
		panic(err)
	}
	return data
}

// Contract returns a small contract whose metadata.json describes the image from Header. It is new
// on each call, so a test may change it.
func Contract() ociimage.Contract {
	return ociimage.Contract{
		Metadata:    Metadata("node-metal", Header()),
		Schemas:     map[string][]byte{"a.json": []byte("{}")},
		Definitions: map[string][]byte{"00-esp.conf": []byte("esp")},
	}
}

// Image returns a chalkos image with the given header and contract. Its store, hash tree, UKI and
// boot loader are a few bytes each.
func Image(t testing.TB, h ociimage.Header, c ociimage.Contract) v1.Image {
	t.Helper()
	contract, err := c.Tar()
	if err != nil {
		t.Fatal(err)
	}
	img, err := ociimage.BuildDisk(h, nil,
		ociimage.BytesBlob(ociimage.StoreType, []byte("store")),
		ociimage.BytesBlob(ociimage.HashTreeType, []byte("hash tree")),
		ociimage.BytesBlob(ociimage.UKIType, []byte("uki")),
		ociimage.BytesBlob(ociimage.BootLoaderType, []byte("boot loader")),
		ociimage.BytesBlob(ociimage.ContractType, contract))
	if err != nil {
		t.Fatal(err)
	}
	return img
}

// Manifests calls ociimage.NewManifests and fails the test on an error.
func Manifests(t testing.TB, root v1.Image, referrers ...v1.Image) *ociimage.Manifests {
	t.Helper()
	ms, err := ociimage.NewManifests(context.Background(), root, referrers...)
	if err != nil {
		t.Fatal(err)
	}
	return ms
}

// DiskImage returns the node image node-metal from a small image directory written by imagetest. It
// has the repart definitions of a whole system region, so that a pull can lay out a disk with it.
func DiskImage(t testing.TB) *ociimage.Manifests {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "node-metal")
	imagetest.WriteDir(t, dir, imagetest.Image{Name: "node-metal", Platform: "metal", Seed: "a"})
	imagetest.WriteDefinitions(t, dir)
	img, closeImage, err := ociimage.FromDirectory(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { closeImage() })
	return Manifests(t, img)
}

// FormatImage is a small image in one supported format, for the tests that every format must pass.
type FormatImage struct {
	Format ociimage.Format
	// Platform is the platform in the image's header.
	Platform string
	Image    *ociimage.Manifests
}

// FormatImages returns one small image for each supported format. A format added to
// ociimage.Formats needs a row here; TestFormatImagesCoverFormats fails until it has one.
func FormatImages(t testing.TB) []FormatImage {
	t.Helper()
	return []FormatImage{
		{Format: ociimage.DiskFormat, Platform: "metal", Image: DiskImage(t)},
		{Format: ociimage.ContainerFormat, Platform: "container", Image: ContainerImage(t, strings.Repeat("cd", 32))},
	}
}

// DescriptorOf returns the descriptor of img's manifest, in the form a contract artifact uses for
// its subject.
func DescriptorOf(t testing.TB, img v1.Image) v1.Descriptor {
	t.Helper()
	d, err := img.Digest()
	if err != nil {
		t.Fatal(err)
	}
	size, err := img.Size()
	if err != nil {
		t.Fatal(err)
	}
	mt, err := img.MediaType()
	if err != nil {
		t.Fatal(err)
	}
	return v1.Descriptor{MediaType: mt, Digest: d, Size: size}
}

// Plain returns a small OCI container image that has nothing to do with chalkos. It is new on each
// call.
func Plain(t testing.TB) v1.Image {
	t.Helper()
	img, err := random.Image(64, 2)
	if err != nil {
		t.Fatal(err)
	}
	return mutate.ConfigMediaType(mutate.MediaType(img, types.OCIManifestSchema1), types.OCIConfigJSON)
}

// Runnable returns a Plain image with the annotations of the container format's root manifest: the
// format, the image name and root hash, and the digest of contract's layer.
func Runnable(t testing.TB, imageName, rootHash string, contract ociimage.Contract) v1.Image {
	t.Helper()
	return mutate.Annotations(Plain(t), map[string]string{
		ociimage.FormatAnnotation:   ociimage.ContainerFormat.Name(),
		ociimage.ContractAnnotation: ContractLayer(t, contract).Digest.String(),
		ociimage.NameAnnotation:     imageName,
		ociimage.RootHashAnnotation: rootHash,
	}).(v1.Image)
}

// ContractLayer returns the contract layer of c, as an image's build writes it.
func ContractLayer(t testing.TB, c ociimage.Contract) ociimage.Blob {
	t.Helper()
	data, err := c.Tar()
	if err != nil {
		t.Fatal(err)
	}
	return ociimage.BytesBlob(ociimage.ContractType, data)
}

// ContainerHeader returns the header of a container image with the given root hash.
func ContainerHeader(rootHash string) ociimage.Header {
	return ociimage.Header{ImageID: "chalkos", RootHash: rootHash, Architecture: "x86-64", Platform: "container"}
}

// ContainerContract returns the contract of the container image lab-container with the given root
// hash: metadata.json and one schema, without repart definitions.
func ContainerContract(rootHash string) ociimage.Contract {
	return ociimage.Contract{
		Metadata: Metadata("lab-container", ContainerHeader(rootHash)),
		Schemas:  map[string][]byte{"a.json": []byte("{}")},
	}
}

// ContractArtifactOf returns the contract artifact with the given header and contract, referring to
// subject.
func ContractArtifactOf(t testing.TB, h ociimage.Header, c ociimage.Contract, subject v1.Image) v1.Image {
	t.Helper()
	img, err := ociimage.BuildContract(h, nil, ContractLayer(t, c), DescriptorOf(t, subject))
	if err != nil {
		t.Fatal(err)
	}
	return img
}

// ContractArtifact returns the contract artifact with ContainerContract(rootHash), referring to
// subject.
func ContractArtifact(t testing.TB, rootHash string, subject v1.Image) v1.Image {
	t.Helper()
	return ContractArtifactOf(t, ContainerHeader(rootHash), ContainerContract(rootHash), subject)
}

// ContainerImage returns a small container image with the given root hash. It consists of a
// Runnable that pins ContainerContract(rootHash), and its ContractArtifact.
func ContainerImage(t testing.TB, rootHash string) *ociimage.Manifests {
	t.Helper()
	runnable := Runnable(t, "lab-container", rootHash, ContainerContract(rootHash))
	return Manifests(t, runnable, ContractArtifact(t, rootHash, runnable))
}

// RunStream lets the test binary act as a container build's stream. A test package that uses
// ContainerBuild must call it first in its TestMain.
//
// If the binary was started through a link named stream, which ContainerBuild creates, RunStream
// writes the file archive.tar beside the link to stdout and exits. The status is 1 if that fails.
// If there is also a link named stream-child beside it, RunStream first starts that link. The child
// imitates a descendant of a stream: it holds the stream's stdout open and blocks reading the file
// hold beside it.
func RunStream() {
	dir := filepath.Dir(os.Args[0])
	switch filepath.Base(os.Args[0]) {
	case "stream":
	case "stream-child":
		f, err := os.Open(filepath.Join(dir, "hold"))
		if err == nil {
			_, err = io.Copy(io.Discard, f)
		}
		if err != nil {
			os.Exit(1)
		}
		os.Exit(0)
	default:
		return
	}
	var err error
	if _, serr := os.Stat(filepath.Join(dir, "stream-child")); serr == nil {
		child := exec.Command(filepath.Join(dir, "stream-child"))
		child.Stdout = os.Stdout
		err = child.Start()
	}
	if err == nil {
		var f *os.File
		if f, err = os.Open(filepath.Join(dir, "archive.tar")); err == nil {
			_, err = io.Copy(os.Stdout, f)
		}
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	os.Exit(0)
}

// Tar returns a tar of files, given as pairs of name and content, in that order.
func Tar(t testing.TB, files ...string) []byte {
	t.Helper()
	var buf bytes.Buffer
	w := tar.NewWriter(&buf)
	for i := 0; i < len(files); i += 2 {
		if err := w.WriteHeader(&tar.Header{Name: files[i], Mode: 0o644, Size: int64(len(files[i+1])), Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(files[i+1])); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// sha returns the hex SHA-256 of b.
func sha(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

// StreamArchive returns the docker archive that a container build's stream writes for the image
// lab-container with the given root hash. As from streamLayeredImage, it has two layers, the config
// with labels for the image's name and root hash, and then manifest.json. If edit is not nil, it
// can change the config and the only entry of manifest.json before they are written.
func StreamArchive(t testing.TB, rootHash string, edit func(config, manifest map[string]any)) []byte {
	t.Helper()
	l1, l2 := Tar(t, "nix/store/a", "a"), Tar(t, "etc/os-release", "ID=chalkos\n")
	config := map[string]any{
		"architecture": "amd64", "os": "linux",
		"config": map[string]any{
			"Entrypoint": []string{"/chalkd", "container-init"},
			"Labels":     map[string]string{ociimage.NameAnnotation: "lab-container", ociimage.RootHashAnnotation: rootHash},
		},
		"rootfs": map[string]any{"type": "layers", "diff_ids": []string{"sha256:" + sha(l1), "sha256:" + sha(l2)}},
	}
	manifest := map[string]any{
		"RepoTags": []string{"chalkos/lab-container:" + rootHash[:12]},
		"Layers":   []string{sha(l1) + "/layer.tar", sha(l2) + "/layer.tar"},
	}
	if edit != nil {
		edit(config, manifest)
	}
	configData, err := json.Marshal(config)
	if err != nil {
		t.Fatal(err)
	}
	manifest["Config"] = sha(configData) + ".json"
	manifestData, err := json.Marshal([]map[string]any{manifest})
	if err != nil {
		t.Fatal(err)
	}
	return Tar(t, sha(l1)+"/layer.tar", string(l1), sha(l2)+"/layer.tar", string(l2),
		sha(configData)+".json", string(configData), "manifest.json", string(manifestData))
}

// ContainerBuild writes a build of the container image lab-container with the given root hash, like
// mkImage. Its stream writes StreamArchive(t, rootHash, nil).
func ContainerBuild(t testing.TB, rootHash string) ociimage.Build {
	t.Helper()
	return ContainerBuildOf(t, rootHash, StreamArchive(t, rootHash, nil))
}

// Stream returns the stream of the container build b, as passed to chalkbuild oci's --stream.
func Stream(b ociimage.Build) string { return b.Inputs[ociimage.StreamInput] }

// ContainerBuildOf writes a build of the container image lab-container with the given root hash and
// returns it in the form chalkbuild oci takes. It contains image/, the image directory with
// ContainerContract(rootHash), and stream, a link to the test binary. The stream writes archive,
// which is stored beside it as archive.tar. The test package's TestMain must call RunStream.
func ContainerBuildOf(t testing.TB, rootHash string, archive []byte) ociimage.Build {
	t.Helper()
	build := t.TempDir()
	for name, data := range ContainerContract(rootHash).Files() {
		path := filepath.Join(build, "image", name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(build, "archive.tar"), archive, 0o644); err != nil {
		t.Fatal(err)
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(self, filepath.Join(build, "stream")); err != nil {
		t.Fatal(err)
	}
	return ociimage.Build{Dir: filepath.Join(build, "image"), Inputs: map[ociimage.BuildInput]string{ociimage.StreamInput: filepath.Join(build, "stream")}}
}

// Layout writes the OCI layout of the image directory in to out, as chalkbuild oci does, and
// returns its manifest's digest.
func Layout(t testing.TB, in, out string) v1.Hash {
	t.Helper()
	img, closeImage, err := ociimage.FromDirectory(context.Background(), in)
	if err != nil {
		t.Fatal(err)
	}
	defer closeImage()
	d, err := ociimage.WriteLayout(context.Background(), Manifests(t, img), out)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

// ReadLayout calls ociimage.ReadLayout and fails the test on an error.
func ReadLayout(t testing.TB, dir string) *ociimage.Manifests {
	t.Helper()
	ms, err := ociimage.ReadLayout(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	return ms
}

// PushDirectory pushes the image in the image directory dir to ref, as chalkbuild oci and push do.
// It returns the reference to its manifest by digest.
func PushDirectory(t testing.TB, dir, ref string) string {
	t.Helper()
	img, closeImage, err := ociimage.FromDirectory(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	defer closeImage()
	return Push(t, img, ref)
}

// Source calls ociimage.KeychainSource and fails the test on an error.
func Source(t testing.TB, ref string) ociimage.Source {
	t.Helper()
	src, err := ociimage.KeychainSource(ref)
	if err != nil {
		t.Fatal(err)
	}
	return src
}

// Push pushes img to ref directly with go-containerregistry and returns the reference to its
// manifest by digest. It checks nothing, so a test can push a tampered or foreign image.
func Push(t testing.TB, img v1.Image, ref string) string {
	t.Helper()
	return PushImages(t, ref, img)[0]
}

// PushImages pushes root and its referrers to ref directly with go-containerregistry, each by
// digest. If ref has a tag, it then tags root. It returns the references by digest. It checks
// nothing, so a test can push what ociimage.Push refuses, such as a second contract.
func PushImages(t testing.TB, ref string, root v1.Image, referrers ...v1.Image) []string {
	t.Helper()
	r, err := ociimage.ParseReference(ref)
	if err != nil {
		t.Fatal(err)
	}
	dest, opts, err := ociimage.Remote(r, Source(t, ref))
	if err != nil {
		t.Fatal(err)
	}
	var pinned []string
	for _, img := range append([]v1.Image{root}, referrers...) {
		d, err := img.Digest()
		if err != nil {
			t.Fatal(err)
		}
		if err := remote.Write(dest.Context().Digest(d.String()), img, opts...); err != nil {
			t.Fatal(err)
		}
		pinned = append(pinned, r.Context().Digest(d.String()).String())
	}
	if _, ok := r.(name.Tag); ok {
		if err := remote.Write(dest, root, opts...); err != nil {
			t.Fatal(err)
		}
	}
	return pinned
}

// PushManifests pushes every manifest of ms to ref with PushImages.
func PushManifests(t testing.TB, ms *ociimage.Manifests, ref string) []string {
	t.Helper()
	return PushImages(t, ref, ms.Root, ms.Referrers...)
}

// AuthRegistry is like Registry, but only answers requests with the given user and password.
// Otherwise it asks for them with a Basic challenge, as a private registry does. It sets
// DOCKER_CONFIG to a docker config with these credentials, so that Push and Read use them through
// the default keychain, as chalkbuild and chalkctl do. The test must therefore not run in parallel.
func AuthRegistry(t testing.TB, user, password string) string {
	t.Helper()
	host := RegistryWith(t, func(w http.ResponseWriter, r *http.Request) bool {
		if u, p, ok := r.BasicAuth(); ok && u == user && p == password {
			return false
		}
		w.Header().Set("WWW-Authenticate", `Basic realm="ocitest"`)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		io.WriteString(w, `{"errors": [{"code": "UNAUTHORIZED", "message": "authentication required"}]}`)
		return true
	})
	dir := t.TempDir()
	auth := base64.StdEncoding.EncodeToString([]byte(user + ":" + password))
	if err := os.WriteFile(filepath.Join(dir, "config.json"), []byte(`{"auths": {"`+host+`": {"auth": "`+auth+`"}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DOCKER_CONFIG", dir)
	return host
}

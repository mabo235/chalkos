package fleet

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/chalkos-dev/chalkos/pkg/arch"
	"github.com/chalkos-dev/chalkos/pkg/ociimage"
	"github.com/chalkos-dev/chalkos/pkg/ociimage/ocitest"
)

// imagesCluster is a set of cluster files whose pools use three images: one directory relative to
// the Cluster's file, one above it, and one with an absolute path.
const imagesCluster = `apiVersion: fleet.chalkos.dev/v1alpha1
kind: Cluster
metadata: {name: homelab}
spec:
  images:
    node-metal: {source: {directory: images/node-metal}}
    node-gpu: {source: {directory: ../builds/./node-gpu}}
    node-kvm: {source: {directory: /srv/images/../images/node-kvm}}
---
apiVersion: fleet.chalkos.dev/v1alpha1
kind: MachinePool
metadata: {name: kvm}
spec: {clusterRef: {name: homelab}, imageName: node-kvm, machines: {cp1: {}}}
---
apiVersion: fleet.chalkos.dev/v1alpha1
kind: MachinePool
metadata: {name: gpu}
spec: {clusterRef: {name: homelab}, imageName: node-gpu, machines: {w1: {}, w2: {}}}
---
apiVersion: fleet.chalkos.dev/v1alpha1
kind: MachinePool
metadata: {name: metal}
spec: {clusterRef: {name: homelab}, imageName: node-metal, machines: {w3: {}}}
`

// TestImage checks that a node gets its pool's image and its directory. A relative directory
// resolves against the Cluster's file, an absolute one is kept as written.
func TestImage(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "lab")
	write(t, dir, "chalkos.yaml", imagesCluster)
	c := homelabCluster(t, dir)
	for node, want := range map[string]struct{ name, dir string }{
		"cp1": {"node-kvm", "/srv/images/node-kvm"},
		"w1":  {"node-gpu", filepath.Join(filepath.Dir(dir), "builds", "node-gpu")},
		"w2":  {"node-gpu", filepath.Join(filepath.Dir(dir), "builds", "node-gpu")},
		"w3":  {"node-metal", filepath.Join(dir, "images", "node-metal")},
	} {
		nc, err := c.Node(node)
		if err != nil || nc.ImageName != want.name || nc.ImageDir != want.dir || nc.ImageOCI != "" {
			t.Errorf("image of %s = %+v, %v; want %s, %s", node, nc, err, want.name, want.dir)
		}
	}
}

// TestLoadRefusesImages refuses images with no source, with two sources, with a reference that
// lacks a registry or a tag, and with an upper-case name.
func TestLoadRefusesImages(t *testing.T) {
	for name, tc := range map[string]struct{ old, new, want string }{
		"an image without a directory": {"node-metal: {source: {directory: images/node-metal}}", "node-metal: {source: {}}",
			"directory"},
		"an image of two sources": {"node-metal: {source: {directory: images/node-metal}}", "node-metal: {source: {directory: images/node-metal, oci: registry.example/lab/node-metal:v1}}",
			"the image node-metal names both directory and oci as its source; name exactly one"},
		"an OCI reference without a tag": {"node-metal: {source: {directory: images/node-metal}}", "node-metal: {source: {oci: registry.example/lab/node-metal}}",
			"is no image reference with a registry and a tag or digest"},
		"an OCI reference without a registry": {"node-metal: {source: {directory: images/node-metal}}", "node-metal: {source: {oci: \"lab/node-metal:v1\"}}",
			"is no image reference with a registry and a tag or digest"},
		"an image name in caps": {"    node-metal: {source:", "    Node-metal: {source:", "Node-metal"},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			if !strings.Contains(imagesCluster, tc.old) {
				t.Fatalf("the documents hold no %q", tc.old)
			}
			write(t, dir, "chalkos.yaml", strings.Replace(imagesCluster, tc.old, tc.new, 1))
			if _, err := Load(t.Context(), filepath.Join(dir, "chalkos.yaml"), Options{}); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("Load = %v, want an error naming %q", err, tc.want)
			}
		})
	}
}

// insecureRegistry returns a Registry document that lets a node reach host, an ocitest registry,
// over plain HTTP.
func insecureRegistry(host string) string {
	return "apiVersion: oci.chalkos.dev/v1alpha1\nkind: Registry\nmetadata: {name: lab}\nspec: {host: \"" + host + "\", insecure: true}\n"
}

// ociCluster writes imagesCluster into dir with the image node-metal at ref. The nodes w3 and w4
// run it, and their config includes the documents in registries, written to registries.yaml.
func ociCluster(t *testing.T, dir, ref, registries string) {
	t.Helper()
	docs := strings.Replace(imagesCluster, "node-metal: {source: {directory: images/node-metal}}", `node-metal: {source: {oci: "`+ref+`"}}`, 1)
	docs = strings.Replace(docs, "machines: {w3: {}}", "machines: {w3: {}, w4: {}}", 1)
	docs = strings.Replace(docs, "spec:\n  images:", "spec:\n  files: [registries.yaml]\n  images:", 1)
	write(t, dir, "chalkos.yaml", docs)
	write(t, dir, "registries.yaml", registries)
}

// TestOCIImageReadOnce checks that an image in a registry is read once for all the nodes that run
// it. The first node resolves the tag to the manifest's digest, and the others reuse the result.
func TestOCIImageReadOnce(t *testing.T) {
	host, manifests := ocitest.CountingRegistry(t)
	ref := host + "/lab/node-metal:v1"
	root := strings.Repeat("ab", 32)
	md := `{"schemaVersion": 0, "id": "chalkos", "name": "node-metal", "platform": "metal", "rootHash": "` + root + `", "kinds": []}`
	c := ociimage.Contract{Metadata: []byte(md), Schemas: map[string][]byte{"a.json": []byte("{}")}, Definitions: map[string][]byte{"00-esp.conf": []byte("[Partition]\n")}}
	pinned := ocitest.Push(t, ocitest.Image(t, ociimage.Header{ImageID: "chalkos", RootHash: root, Architecture: "x86-64", Platform: "metal"}, c), ref)
	manifests.Store(0)
	dir := t.TempDir()
	ociCluster(t, dir, ref, insecureRegistry(host))
	loaded := homelabCluster(t, dir)
	for _, node := range []string{"w3", "w4"} {
		nc, err := loaded.Node(node)
		if err != nil {
			t.Fatal(err)
		}
		if nc.ImageOCI != ref || nc.ImageDir != "" {
			t.Errorf("%s runs %q from %q", node, nc.ImageOCI, nc.ImageDir)
		}
		got, err := nc.Resolve()
		if err != nil || got.Platform != "metal" || got.Name != "node-metal" || got.RootHash != root {
			t.Errorf("Resolve(%s) = %+v, %v", node, got, err)
		}
		if a, err := nc.Artifact(); err != nil || a.Reference != pinned {
			t.Errorf("Artifact(%s) = %+v, %v; want %s", node, a, err, pinned)
		}
	}
	if n := manifests.Load(); n != 1 {
		t.Errorf("the registry answered %d manifest requests, want 1", n)
	}
}

// TestOCIContainerImage resolves a container image in a registry. The reference names the runnable
// image, and the contract is found as its referrer.
func TestOCIContainerImage(t *testing.T) {
	host := ocitest.Registry(t)
	ref := host + "/lab/lab-container:v1"
	ms := ocitest.ContainerImage(t, strings.Repeat("cd", 32))
	pinned := ocitest.PushManifests(t, ms, ref)
	dir := t.TempDir()
	ociCluster(t, dir, ref, insecureRegistry(host))
	nc, err := homelabCluster(t, dir).Node("w3")
	if err != nil {
		t.Fatal(err)
	}
	md, err := nc.Resolve()
	if err != nil || md.Platform != "container" || md.Name != "lab-container" || md.RootHash != ms.Header.RootHash {
		t.Errorf("Resolve = %+v, %v", md, err)
	}
	a, err := nc.Artifact()
	if err != nil || a.Format != ociimage.ContainerFormat || a.Header.Platform != "container" || a.Reference != pinned[0] || a.ContractReference != pinned[1] {
		t.Errorf("Artifact = %+v, %v; want the container image %s with the contract %s", a, err, pinned[0], pinned[1])
	}
}

// TestOCIImageReadFromSources checks that Options.Sources replaces the documents' sources. The
// registry is reached over plain HTTP, which no Registry document allows.
func TestOCIImageReadFromSources(t *testing.T) {
	host := ocitest.Registry(t)
	ref := host + "/lab/node-metal:v1"
	root := strings.Repeat("ab", 32)
	md := `{"schemaVersion": 0, "id": "chalkos", "name": "node-metal", "platform": "metal", "rootHash": "` + root + `", "kinds": []}`
	c := ociimage.Contract{Metadata: []byte(md), Schemas: map[string][]byte{"a.json": []byte("{}")}, Definitions: map[string][]byte{"00-esp.conf": []byte("[Partition]\n")}}
	pinned := ocitest.Push(t, ocitest.Image(t, ociimage.Header{ImageID: "chalkos", RootHash: root, Architecture: "x86-64", Platform: "metal"}, c), ref)
	dir := t.TempDir()
	ociCluster(t, dir, ref, "")
	for name, opts := range map[string]Options{
		"the documents": {},
		"the sources":   {Sources: func(ref string) ([]ociimage.Source, error) { return []ociimage.Source{ocitest.Source(t, ref)}, nil }},
	} {
		t.Run(name, func(t *testing.T) {
			s, err := Load(t.Context(), filepath.Join(dir, "chalkos.yaml"), opts)
			if err != nil {
				t.Fatal(err)
			}
			loaded, _ := s.Cluster("homelab")
			nc, err := loaded.Node("w3")
			if err != nil {
				t.Fatal(err)
			}
			a, err := nc.Artifact()
			if opts.Sources == nil {
				if err == nil || !strings.Contains(err.Error(), "plain HTTP") {
					t.Errorf("Artifact = %v, want plain HTTP refused", err)
				}
				return
			}
			if err != nil || a.Reference != pinned {
				t.Errorf("Artifact = %+v, %v; want %s", a, err, pinned)
			}
		})
	}
}

// TestOCIImageReadFailsOnce checks that a reference missing from the registry is read once, and
// that every node that runs it gets the error.
func TestOCIImageReadFailsOnce(t *testing.T) {
	host, manifests := ocitest.CountingRegistry(t)
	ref := host + "/lab/node-metal:v1"
	dir := t.TempDir()
	ociCluster(t, dir, ref, insecureRegistry(host))
	loaded := homelabCluster(t, dir)
	for _, node := range []string{"w3", "w4"} {
		nc, err := loaded.Node(node)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := nc.Resolve(); err == nil || !strings.Contains(err.Error(), "the image node-metal of node "+node+": ") {
			t.Errorf("Resolve(%s) = %v", node, err)
		}
	}
	if n := manifests.Load(); n != 1 {
		t.Errorf("the registry answered %d manifest requests, want 1", n)
	}
}

// stalledRegistry starts a registry that accepts connections but does not answer until the test
// ends. It returns the registry's host.
func stalledRegistry(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	conns := make(chan net.Conn, 16)
	t.Cleanup(func() {
		l.Close()
		for {
			select {
			case c := <-conns:
				c.Close()
			default:
				return
			}
		}
	})
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			select {
			case conns <- c:
			default:
				c.Close()
			}
		}
	}()
	return l.Addr().String()
}

// TestOCIImageReadEnds checks that a read of a registry that never answers ends with the command's
// context, or else after the read timeout.
func TestOCIImageReadEnds(t *testing.T) {
	for name, cancelled := range map[string]bool{"cancelled": true, "timed out": false} {
		t.Run(name, func(t *testing.T) {
			ref := stalledRegistry(t) + "/lab/node-metal:v1"
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			s := &Documents{ctx: ctx}
			if cancelled {
				time.AfterFunc(100*time.Millisecond, cancel)
			} else {
				defer func(d time.Duration) { readTimeout = d }(readTimeout)
				readTimeout = 100 * time.Millisecond
			}
			done := make(chan error, 1)
			go func() {
				_, err := s.artifact(artifactKey{ref: ref, architecture: arch.Default}, nil)
				done <- err
			}()
			select {
			case err := <-done:
				if err == nil {
					t.Fatal("Artifact read an image from a registry that never answers")
				}
				if !cancelled && !strings.Contains(err.Error(), "did not answer within 100ms") {
					t.Errorf("Artifact = %v", err)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("Artifact still waits for a registry that never answers")
			}
		})
	}
}

// TestImageOfTheNodesArchitecture gives the nodes of one pool the images of their architectures
// from one index: the machine's own architecture, else its pool's, else x86-64.
func TestImageOfTheNodesArchitecture(t *testing.T) {
	host := ocitest.Registry(t)
	ref := host + "/lab/node-metal:v1"
	pinned := map[string]string{}
	for a, root := range map[string]string{"x86-64": strings.Repeat("ab", 32), "arm64": strings.Repeat("cd", 32)} {
		h, c := ocitest.Header(), ocitest.Contract()
		h.Architecture, h.RootHash = a, root
		c.Metadata = ocitest.Metadata("node-metal", h)
		pinned[a] = ocitest.Push(t, ocitest.Image(t, h, c), ref+"-"+a)
	}
	index, err := ociimage.PushIndex(t.Context(), ref, []string{pinned["x86-64"], pinned["arm64"]}, ocitest.Source(t, ref))
	if err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct{ pool, w3, w4 string }{
		"none":    {"", "x86-64", "arm64"},
		"default": {"architecture: arm64, ", "arm64", "arm64"},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			ociCluster(t, dir, ref, insecureRegistry(host))
			file := filepath.Join(dir, "chalkos.yaml")
			docs, err := os.ReadFile(file)
			if err != nil {
				t.Fatal(err)
			}
			write(t, dir, "chalkos.yaml", strings.Replace(string(docs), "machines: {w3: {}, w4: {}}", tc.pool+"machines: {w3: {}, w4: {architecture: arm64}}", 1))
			c := homelabCluster(t, dir)
			for node, want := range map[string]string{"w3": tc.w3, "w4": tc.w4} {
				nc, err := c.Node(node)
				if err != nil {
					t.Fatal(err)
				}
				a, err := nc.Artifact()
				if err != nil {
					t.Fatal(err)
				}
				if c.Architecture(node) != want || a.Reference != pinned[want] || a.Index != index {
					t.Errorf("%s of %s gets %s of %s, want %s of %s", node, c.Architecture(node), a.Reference, a.Index, pinned[want], index)
				}
			}
			if got := c.ImageArchitecture(ref); got != tc.w3 {
				t.Errorf("ImageArchitecture = %s, want that of w3, %s", got, tc.w3)
			}
		})
	}
}

// TestUnknownArchitecture refuses a machine of an architecture chalkos builds no images for.
func TestUnknownArchitecture(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, "chalkos.yaml", strings.Replace(imagesCluster, "machines: {w3: {}}", "machines: {w3: {architecture: amd64}}", 1))
	if _, err := Load(t.Context(), filepath.Join(dir, "chalkos.yaml"), Options{}); err == nil || !strings.Contains(err.Error(), "architecture") {
		t.Errorf("Load = %v, want an error about the architecture", err)
	}
}

// TestTagMovedBetweenArchitectures moves the tag to a new release after the first architecture was
// read. The other architecture must still come from the release read first.
func TestTagMovedBetweenArchitectures(t *testing.T) {
	host := ocitest.Registry(t)
	ref := host + "/lab/node-metal:v1"
	release := func(name string) map[string]string {
		pinned := map[string]string{}
		for _, a := range []string{"x86-64", "arm64"} {
			h, c := ocitest.Header(), ocitest.Contract()
			h.Architecture, h.Tag = a, name
			c.Metadata = ocitest.Metadata("node-metal", h)
			pinned[a] = ocitest.Push(t, ocitest.Image(t, h, c), ref+"-"+name+"-"+a)
		}
		if _, err := ociimage.PushIndex(t.Context(), ref, []string{pinned["x86-64"], pinned["arm64"]}, ocitest.Source(t, ref)); err != nil {
			t.Fatal(err)
		}
		return pinned
	}
	first := release("first")
	dir := t.TempDir()
	ociCluster(t, dir, ref, insecureRegistry(host))
	file := filepath.Join(dir, "chalkos.yaml")
	docs, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	write(t, dir, "chalkos.yaml", strings.Replace(string(docs), "machines: {w3: {}, w4: {}}", "machines: {w3: {}, w4: {architecture: arm64}}", 1))
	c := homelabCluster(t, dir)
	for _, node := range []string{"w3", "w4"} {
		nc, err := c.Node(node)
		if err != nil {
			t.Fatal(err)
		}
		a, err := nc.Artifact()
		if err != nil {
			t.Fatal(err)
		}
		if want := first[c.Architecture(node)]; a.Reference != want {
			t.Errorf("%s gets %s, want %s of the first release", node, a.Reference, want)
		}
		release("second")
	}
}

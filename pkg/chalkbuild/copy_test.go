package chalkbuild

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/layout"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/random"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/static"
	"github.com/google/go-containerregistry/pkg/v1/types"

	"github.com/chalkos-dev/chalkos/pkg/ociimage"
	"github.com/chalkos-dev/chalkos/pkg/ociimage/ocitest"
)

// parse parses the reference s.
func parse(t *testing.T, s string) name.Reference {
	t.Helper()
	r, err := name.ParseReference(s)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// rawManifest is a manifest with the exact bytes and media type that a registry stores.
type rawManifest struct {
	raw       []byte
	mediaType types.MediaType
}

func (m rawManifest) RawManifest() ([]byte, error)        { return m.raw, nil }
func (m rawManifest) MediaType() (types.MediaType, error) { return m.mediaType, nil }

// manifestList pushes two Docker images, for linux/amd64 and linux/arm64, and a tagged Docker
// manifest list of them to repo on host. The list is indented in a way go-containerregistry would
// not write, so a copy that re-encodes it is noticed. It returns the list's bytes and digest and
// the digests of the images.
func manifestList(t *testing.T, host, repo, tag string) (raw []byte, digest v1.Hash, children []v1.Hash) {
	t.Helper()
	var entries []string
	for _, arch := range []string{"amd64", "arm64"} {
		img, err := random.Image(64, 2)
		if err != nil {
			t.Fatal(err)
		}
		d, err := img.Digest()
		if err != nil {
			t.Fatal(err)
		}
		size, err := img.Size()
		if err != nil {
			t.Fatal(err)
		}
		if err := remote.Write(parse(t, host+"/"+repo+"@"+d.String()), img); err != nil {
			t.Fatal(err)
		}
		children = append(children, d)
		entries = append(entries, fmt.Sprintf(`      {
         "mediaType": %q,
         "size": %d,
         "digest": %q,
         "platform": {"architecture": %q, "os": "linux"}
      }`, types.DockerManifestSchema2, size, d, arch))
	}
	raw = fmt.Appendf(nil, "{\n   \"schemaVersion\": 2,\n   \"mediaType\": %q,\n   \"manifests\": [\n%s\n   ]\n}", types.DockerManifestList, strings.Join(entries, ",\n"))
	if err := remote.Put(parse(t, host+"/"+repo+":"+tag), rawManifest{raw, types.DockerManifestList}); err != nil {
		t.Fatal(err)
	}
	digest, _, err := v1.SHA256(bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	return raw, digest, children
}

// checkList checks that ref is the manifest list raw with the same bytes and media type. Each child
// must be in the list's repository as a Docker image.
func checkList(t *testing.T, ref string, raw []byte, children []v1.Hash) {
	t.Helper()
	r := parse(t, ref)
	desc, err := remote.Get(r)
	if err != nil {
		t.Fatalf("get %s: %v", ref, err)
	}
	if desc.MediaType != types.DockerManifestList || !bytes.Equal(desc.Manifest, raw) {
		t.Errorf("%s is a %s of %q, want the Docker manifest list %q", ref, desc.MediaType, desc.Manifest, raw)
	}
	repo := r.Context()
	for _, d := range children {
		child, err := remote.Get(repo.Digest(d.String()))
		if err != nil {
			t.Errorf("get the child %s: %v", d, err)
		} else if child.MediaType != types.DockerManifestSchema2 {
			t.Errorf("the child %s is a %s, want %s", d, child.MediaType, types.DockerManifestSchema2)
		}
	}
}

// TestCopyManifestList copies a Docker manifest list of two platforms from a registry to a
// directory, and from there to another registry. The list and its images keep their bytes, media
// types and digests. Repeating a copy finds the image already there.
func TestCopyManifestList(t *testing.T) {
	src, dst := ocitest.Registry(t), ocitest.Registry(t)
	raw, digest, children := manifestList(t, src, "k8s/kube-apiserver", "v1.37.3")
	ref := src + "/k8s/kube-apiserver:v1.37.3@" + digest.String()
	dir := filepath.Join(t.TempDir(), "images", "containers")

	if status, stdout, stderr := run("copy", "--to", dir, ref); status != 0 || stdout != "copied "+ref+" to "+dir+"\n" {
		t.Fatalf("copy to the directory = %d, stdout %q, stderr %q", status, stdout, stderr)
	}
	idx, err := layout.ImageIndexFromPath(dir)
	if err != nil {
		t.Fatal(err)
	}
	im, err := idx.IndexManifest()
	if err != nil {
		t.Fatal(err)
	}
	if len(im.Manifests) != 1 {
		t.Fatalf("index.json holds %d entries, want 1", len(im.Manifests))
	}
	if d := im.Manifests[0]; d.MediaType != types.DockerManifestList || d.Digest != digest || d.Annotations[nameAnnotation] != src+"/k8s/kube-apiserver:v1.37.3" || d.Annotations[tagAnnotation] != "v1.37.3" {
		t.Errorf("index.json's entry = %+v", d)
	}
	if got, err := os.ReadFile(filepath.Join(dir, "blobs", "sha256", digest.Hex)); err != nil || !bytes.Equal(got, raw) {
		t.Errorf("the list's blob = %q, %v; want %q", got, err, raw)
	}
	if status, stdout, stderr := run("copy", "--to", dir, ref); status != 0 || stdout != dir+" holds "+ref+" already\n" {
		t.Errorf("copy to the directory again = %d, stdout %q, stderr %q", status, stdout, stderr)
	}

	// In the directory, the list has the name of the original registry, which cluster files pin.
	pinned := "registry.k8s.io/kube-apiserver:v1.37.3@" + digest.String()
	if status, stdout, stderr := run("copy", "--from", dir, "--to", dst, pinned); status != 0 || stdout != "copied "+pinned+" to "+dst+"\n" {
		t.Fatalf("copy to the registry = %d, stdout %q, stderr %q", status, stdout, stderr)
	}
	checkList(t, dst+"/registry.k8s.io/kube-apiserver:v1.37.3", raw, children)
	if status, stdout, stderr := run("copy", "--from", dir, "--to", dst, pinned); status != 0 || stdout != dst+" holds "+pinned+" already\n" {
		t.Errorf("copy to the registry again = %d, stdout %q, stderr %q", status, stdout, stderr)
	}
}

// TestCopyToIPv6Registries copies from a directory to two TLS registries at literal IPv6 addresses.
// It uses --ca, --client-file and a --refs file, in which one reference has only a digest.
func TestCopyToIPv6Registries(t *testing.T) {
	dir := t.TempDir()
	src := ocitest.Registry(t)
	raw, digest, children := manifestList(t, src, "k8s/pause", "3.10")
	images := filepath.Join(dir, "images")
	if status, _, stderr := run("copy", "--to", images, src+"/k8s/pause@"+digest.String()); status != 0 {
		t.Fatalf("copy to the directory = %d, stderr %q", status, stderr)
	}
	ca, caFile, clientFile := ocitest.ClusterCAFiles(t, dir)
	backend1, backend2 := ocitest.Registry(t), ocitest.Registry(t)
	host1, _, clients1 := ocitest.TLSRegistryOn(t, ca, backend1, "[::1]:0")
	host2, _, clients2 := ocitest.TLSRegistryOn(t, ca, backend2, "[::1]:0")
	if !strings.HasPrefix(host1, "[::1]:") {
		t.Fatalf("the registry's host is %s, not at an IPv6 literal", host1)
	}
	tagged, byDigest := "registry.k8s.io/pause:3.10@"+digest.String(), "registry.k8s.io/pause@"+digest.String()
	refs := filepath.Join(dir, "refs.txt")
	if err := os.WriteFile(refs, []byte("# the pod sandbox\n"+tagged+"\n\n"+byDigest+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	status, stdout, stderr := run("copy", "--from", images, "--refs", refs, "--ca", caFile, "--client-file", clientFile, "--to", host1, "--to", host2)
	want := "copied " + tagged + " to " + host1 + "\ncopied " + tagged + " to " + host2 + "\n" +
		host1 + " holds " + byDigest + " already\n" + host2 + " holds " + byDigest + " already\n"
	if status != 0 || stdout != want {
		t.Fatalf("copy = %d, stdout %q, stderr %q; want stdout %q", status, stdout, stderr, want)
	}
	for _, backend := range []string{backend1, backend2} {
		checkList(t, backend+"/registry.k8s.io/pause:3.10", raw, children)
	}
	for _, clients := range []interface{ Load(any) (any, bool) }{clients1, clients2} {
		if _, ok := clients.Load("admin"); !ok {
			t.Error("a registry saw no client certificate of admin")
		}
	}

	// The registry refuses requests without the client file, and copy lists the copies that failed.
	status, _, stderr = run("copy", "--from", images, "--ca", caFile, "--to", host1, "--to", host2, tagged)
	if status != 1 || !strings.Contains(stderr, "certificate required") || !strings.Contains(stderr, "2 of 2 copies failed") {
		t.Errorf("copy without a client file = %d, stderr %q", status, stderr)
	}
}

// TestCopyRefusesTags checks that a reference without a digest is refused while the others are
// still copied, and that the command then fails. With --allow-tags, copy resolves the tag and
// prints its digest.
func TestCopyRefusesTags(t *testing.T) {
	src := ocitest.Registry(t)
	_, digest, _ := manifestList(t, src, "library/busybox", "1.37.0")
	dir := filepath.Join(t.TempDir(), "images")
	tag := src + "/library/busybox:1.37.0"

	status, stdout, stderr := run("copy", "--to", dir, tag, tag+"@"+digest.String())
	if status != 1 || stdout != "copied "+tag+"@"+digest.String()+" to "+dir+"\n" || !strings.Contains(stderr, tag+" names no digest") || !strings.Contains(stderr, "1 of 2 copies failed") {
		t.Errorf("copy of a tag = %d, stdout %q, stderr %q", status, stdout, stderr)
	}
	status, stdout, stderr = run("copy", "--allow-tags", "--to", dir, tag)
	if want := "resolved " + tag + " to " + tag + "@" + digest.String() + "\n" + dir + " holds " + tag + "@" + digest.String() + " already\n"; status != 0 || stdout != want {
		t.Errorf("copy --allow-tags = %d, stdout %q, stderr %q; want %q", status, stdout, stderr, want)
	}
}

// TestCopyArguments checks that a copy without references or without --to is a usage error.
func TestCopyArguments(t *testing.T) {
	for name, args := range map[string][]string{
		"no reference": {"copy", "--to", "images"},
		"no --to":      {"copy", "registry.k8s.io/pause:3.10@sha256:" + strings.Repeat("0", 64)},
	} {
		t.Run(name, func(t *testing.T) {
			if status, _, stderr := run(args...); status != 2 {
				t.Errorf("copy = %d, stderr %q", status, stderr)
			}
		})
	}
}

// TestDestinations checks how registry hosts are told from directories, and how references map to
// paths on a cluster registry.
func TestDestinations(t *testing.T) {
	for to, want := range map[string]bool{
		"[fdc8:a1b2:c3d4:ff::11]:5000": true,
		"192.168.1.11:5000":            true,
		"registry.lan":                 true,
		"localhost":                    true,
		"images/containers":            false,
		"images":                       false,
		"./registry.lan":               false,
	} {
		if got := isRegistry(to); got != want {
			t.Errorf("isRegistry(%q) = %v, want %v", to, got, want)
		}
	}
	for ref, want := range map[string]string{
		"docker.io/library/busybox:1.37.0@sha256:" + strings.Repeat("a", 64):   "[::1]:5000/docker.io/library/busybox:1.37.0",
		"registry.k8s.io/pause@sha256:" + strings.Repeat("b", 64):              "[::1]:5000/registry.k8s.io/pause@sha256:" + strings.Repeat("b", 64),
		"ghcr.io/flannel-io/flannel:v0.27.0@sha256:" + strings.Repeat("c", 64): "[::1]:5000/ghcr.io/flannel-io/flannel:v0.27.0",
	} {
		r, err := parseImageRef(ref)
		if err != nil {
			t.Fatal(err)
		}
		if got, err := r.on("[::1]:5000"); err != nil || got.String() != want {
			t.Errorf("%s on [::1]:5000 = %v, %v; want %s", ref, got, err, want)
		}
	}
}

// pinnedRef adds img's digest to ref, a repository with a tag.
func pinnedRef(t *testing.T, ref string, img v1.Image) string {
	t.Helper()
	d, err := img.Digest()
	if err != nil {
		t.Fatal(err)
	}
	return ref + "@" + d.String()
}

// unpinned returns ref without its digest.
func unpinned(ref string) string {
	name, _, _ := strings.Cut(ref, "@")
	return name
}

// copiedAs returns what copy prints after the reference of an image: its format and referrers if it
// has referrers.
func copiedAs(t *testing.T, fi ocitest.FormatImage) string {
	t.Helper()
	descs, err := fi.Image.Descriptors()
	if err != nil {
		t.Fatal(err)
	}
	switch fi.Format {
	case ociimage.DiskFormat:
		return ""
	case ociimage.ContainerFormat:
		return " (container format, referrer " + descs[1].Digest.String() + ")"
	}
	t.Fatalf("no output of copy is known for the %s format", fi.Format.Name())
	return ""
}

// checkRead checks that the image at ref, on a registry, has the format and header of ms.
func checkRead(t *testing.T, how, ref string, ms *ociimage.Manifests) {
	t.Helper()
	a, err := ociimage.Read(context.Background(), ref, nil)
	if err != nil || a.Format != ms.Format || a.Header != ms.Header {
		t.Errorf("Read %s after %s = %+v, %v", ref, how, a, err)
	}
}

// checkDirEntries checks that the copy directory's index.json has exactly the entries of ms: its
// root by name, then each referrer by artifact type. Referrers must have no name, or containerd's
// image import would take them for images.
func checkDirEntries(t *testing.T, dir, name string, ms *ociimage.Manifests) {
	t.Helper()
	idx, err := layout.ImageIndexFromPath(dir)
	if err != nil {
		t.Fatal(err)
	}
	im, err := idx.IndexManifest()
	if err != nil {
		t.Fatal(err)
	}
	want, err := ms.Descriptors()
	if err != nil {
		t.Fatal(err)
	}
	if len(im.Manifests) != len(want) {
		t.Fatalf("index.json names %v, want %v", im.Manifests, want)
	}
	for i, got := range im.Manifests {
		wantName := ""
		if i == 0 {
			wantName = name
		}
		// Another writer may have added the root's entry with a different artifact type.
		if got.Digest != want[i].Digest || i > 0 && got.ArtifactType != want[i].ArtifactType || got.Annotations[nameAnnotation] != wantName {
			t.Errorf("index.json's entry %d = %+v, want %s of the artifact type %q named %q", i, got, want[i].Digest, want[i].ArtifactType, wantName)
		}
	}
}

// checkEmpty checks that a failed copy did not create the directory to, or any repository on the
// registry to.
func checkEmpty(t *testing.T, to string) {
	t.Helper()
	if !isRegistry(to) {
		if _, err := os.Stat(to); err == nil {
			t.Errorf("the copy created %s", to)
		}
		return
	}
	reg, err := name.NewRegistry(to)
	if err != nil {
		t.Fatal(err)
	}
	if repos, err := remote.Catalog(context.Background(), reg); err != nil || len(repos) > 0 {
		t.Errorf("%s holds %v, %v", to, repos, err)
	}
}

// TestCopyEveryFormat copies an image of each format between registries with and without the
// referrers API, into a directory, and from there on. Every manifest of the format is copied, so
// Read finds the image at each destination. A second copy finds it already there.
func TestCopyEveryFormat(t *testing.T) {
	ctx := context.Background()
	for _, fi := range ocitest.FormatImages(t) {
		for srcKind, newSrc := range ocitest.RegistryKinds {
			for dstKind, newDst := range ocitest.RegistryKinds {
				t.Run(fi.Format.Name()+"/"+srcKind+" to "+dstKind, func(t *testing.T) {
					src, dst := newSrc(t, nil), newDst(t, nil)
					from := pinnedRef(t, src+"/x/"+fi.Format.Name()+":v1", fi.Image.Root)
					ocitest.PushManifests(t, fi.Image, from)
					// copy refuses a registry with a port in the reference, as the test's registry
					// has. So this case reads the image with fromRegistry and calls copyTo
					// directly.
					published := pinnedRef(t, "ghcr.io/example/"+fi.Format.Name()+":v1", fi.Image.Root)

					r, err := parseImageRef(from)
					if err != nil {
						t.Fatal(err)
					}
					m, err := fromRegistry(ctx, r)
					if err != nil {
						t.Fatal(err)
					}
					p, err := parseImageRef(published)
					if err != nil {
						t.Fatal(err)
					}
					for i, want := range []bool{false, true} {
						if present, err := (copier{}).copyTo(ctx, dst, p, m); err != nil || present != want {
							t.Fatalf("copy %d to the registry = %v, %v; want %v", i+1, present, err, want)
						}
					}
					checkRead(t, "registry to registry", dst+"/"+unpinned(published), fi.Image)

					dir := filepath.Join(t.TempDir(), "images")
					if status, stdout, stderr := run("copy", "--to", dir, from); status != 0 || stdout != "copied "+from+copiedAs(t, fi)+" to "+dir+"\n" {
						t.Fatalf("copy to the directory = %d, %q, %q", status, stdout, stderr)
					}
					checkDirEntries(t, dir, unpinned(from), fi.Image)
					if status, stdout, stderr := run("copy", "--to", dir, from); status != 0 || stdout != dir+" holds "+from+" already\n" {
						t.Errorf("copy to the directory again = %d, %q, %q", status, stdout, stderr)
					}

					again := newDst(t, nil)
					if status, stdout, stderr := run("copy", "--from", dir, "--to", again, published); status != 0 || stdout != "copied "+published+copiedAs(t, fi)+" to "+again+"\n" {
						t.Fatalf("copy from the directory = %d, %q, %q", status, stdout, stderr)
					}
					checkRead(t, "directory to registry", again+"/"+unpinned(published), fi.Image)
					if status, stdout, stderr := run("copy", "--from", dir, "--to", again, published); status != 0 || stdout != again+" holds "+published+" already\n" {
						t.Errorf("copy from the directory again = %d, %q, %q", status, stdout, stderr)
					}

					// With --allow-tags, a tag finds the image in the directory.
					other := filepath.Join(t.TempDir(), "other")
					want := "resolved " + unpinned(from) + " to " + from + "\ncopied " + from + copiedAs(t, fi) + " to " + other + "\n"
					if status, stdout, stderr := run("copy", "--allow-tags", "--from", dir, "--to", other, unpinned(from)); status != 0 || stdout != want {
						t.Errorf("copy --allow-tags from the directory = %d, %q, %q; want %q", status, stdout, stderr, want)
					}
					checkDirEntries(t, other, unpinned(from), fi.Image)
				})
			}
		}
	}
}

// describe lists every referrer and uses the plural for more than one.
func TestDescribe(t *testing.T) {
	rootHash := strings.Repeat("cd", 32)
	ms := ocitest.ContainerImage(t, rootHash)
	second := ocitest.ContractArtifactOf(t, ocitest.ContainerHeader(rootHash), ocitest.ContainerContract(rootHash), ms.Root)
	second = mutate.Annotations(second, map[string]string{"second": "yes"}).(v1.Image)
	a, _ := ms.Referrers[0].Digest()
	b, _ := second.Digest()
	for want, refs := range map[string][]v1.Image{
		" (container format, referrer " + a.String() + ")":                      {ms.Referrers[0]},
		" (container format, referrers " + a.String() + ", " + b.String() + ")": {ms.Referrers[0], second},
	} {
		got, err := describe(image{chalkos: &ociimage.Manifests{Format: ociimage.ContainerFormat, Root: ms.Root, Referrers: refs}})
		if err != nil || got != want {
			t.Errorf("describe = %q, %v; want %q", got, err, want)
		}
	}
	if got, err := describe(image{chalkos: ocitest.DiskImage(t)}); err != nil || got != "" {
		t.Errorf("describe(a node image) = %q, %v", got, err)
	}
}

// TestCopyCompletesAContainerImage copies a container image to a registry and a directory that
// already have its runnable manifest but not its contract. The copy must add the contract and not
// report the image as already there.
func TestCopyCompletesAContainerImage(t *testing.T) {
	ms := ocitest.ContainerImage(t, strings.Repeat("cd", 32))
	contract, _ := ms.Referrers[0].Digest()
	src := ocitest.Registry(t)
	from := pinnedRef(t, src+"/x/lab-container:v1", ms.Root)
	ocitest.PushManifests(t, ms, from)
	published := pinnedRef(t, "ghcr.io/example/lab-container:v1", ms.Root)

	for kind, dst := range ocitest.Registries(t) {
		t.Run(kind, func(t *testing.T) {
			ocitest.Push(t, ms.Root, dst+"/"+unpinned(published))
			dir := filepath.Join(t.TempDir(), "images")
			if status, _, stderr := run("copy", "--to", dir, from); status != 0 {
				t.Fatalf("copy to the directory = %d, %q", status, stderr)
			}
			want := "copied " + published + " (container format, referrer " + contract.String() + ") to " + dst + "\n"
			if status, stdout, stderr := run("copy", "--from", dir, "--to", dst, published); status != 0 || stdout != want {
				t.Fatalf("copy to a registry with the runnable manifest alone = %d, %q, %q", status, stdout, stderr)
			}
			checkRead(t, "completing the image", dst+"/"+unpinned(published), ms)
		})
	}

	// A directory whose index names the runnable manifest but not the contract.
	dir := filepath.Join(t.TempDir(), "images")
	p, err := layout.Write(dir, empty.Index)
	if err != nil {
		t.Fatal(err)
	}
	if err := p.AppendImage(ms.Root, layout.WithAnnotations(map[string]string{nameAnnotation: unpinned(from), tagAnnotation: "v1"})); err != nil {
		t.Fatal(err)
	}
	want := "copied " + from + " (container format, referrer " + contract.String() + ") to " + dir + "\n"
	if status, stdout, stderr := run("copy", "--to", dir, from); status != 0 || stdout != want {
		t.Fatalf("copy to a directory with the runnable manifest alone = %d, %q, %q", status, stdout, stderr)
	}
	checkDirEntries(t, dir, unpinned(from), ms)
}

// TestCopyRefusesChalkosImagesItCannotCarry checks that copy refuses these sources, from a registry
// and from a directory, and copies nothing:
//
//   - a runnable image without its contract, with a hint that fits the source;
//   - a contract given by its own digest;
//   - an index that contains a chalkos image without its contract.
func TestCopyRefusesChalkosImagesItCannotCarry(t *testing.T) {
	rootHash := strings.Repeat("cd", 32)
	bare := ocitest.Runnable(t, "lab-container", rootHash, ocitest.ContainerContract(rootHash))
	ms := ocitest.ContainerImage(t, rootHash)
	idx := mutate.AppendManifests(empty.Index, mutate.IndexAddendum{Add: ms.Root})
	src := ocitest.Registry(t)
	ocitest.PushManifests(t, ms, pinnedRef(t, src+"/x/lab-container:v1", ms.Root))
	if err := remote.WriteIndex(parse(t, src+"/x/index:v1"), idx); err != nil {
		t.Fatal(err)
	}
	idxDigest, err := idx.Digest()
	if err != nil {
		t.Fatal(err)
	}
	srcDir := filepath.Join(t.TempDir(), "source")
	p, err := layout.Write(srcDir, empty.Index)
	if err != nil {
		t.Fatal(err)
	}
	if err := p.AppendImage(bare); err != nil {
		t.Fatal(err)
	}
	if err := p.AppendIndex(idx); err != nil {
		t.Fatal(err)
	}

	const pushHint = "chalkbuild: push the container image's OCI layout with chalkbuild push"
	const dirHint = "chalkbuild: copy the image into the directory again from a registry that holds its contract"
	const inIndex = "no chalkos referrer"
	for name, tc := range map[string]struct {
		from, ref string
		want      []string
	}{
		"a runnable without its contract from a registry": {
			ref:  pinnedRef(t, src+"/x/bare:v1", bare),
			want: []string{"no chalkos referrer", pushHint},
		},
		"a runnable without its contract from a directory": {
			from: srcDir,
			ref:  pinnedRef(t, "ghcr.io/example/bare:v1", bare),
			want: []string{"from " + srcDir + ": no chalkos referrer", dirHint},
		},
		"a contract by its digest": {
			ref:  pinnedRef(t, src+"/x/lab-container:v1", ms.Referrers[0]),
			want: []string{"is the image of no supported format"},
		},
		"an index from a registry": {
			ref:  src + "/x/index:v1@" + idxDigest.String(),
			want: []string{inIndex},
		},
		"an index from a directory": {
			from: srcDir,
			ref:  "ghcr.io/example/index:v1@" + idxDigest.String(),
			want: []string{inIndex},
		},
	} {
		t.Run(name, func(t *testing.T) {
			if name == "a runnable without its contract from a registry" {
				ocitest.Push(t, bare, tc.ref)
			}
			for _, to := range []string{filepath.Join(t.TempDir(), "images"), ocitest.Registry(t)} {
				args := []string{"copy", "--to", to, tc.ref}
				if tc.from != "" {
					args = append(args, "--from", tc.from)
				}
				status, stdout, stderr := run(args...)
				if status != 1 || stdout != "" {
					t.Errorf("copy to %s = %d, %q, %q", to, status, stdout, stderr)
				}
				for _, w := range tc.want {
					if !strings.Contains(stderr, w) {
						t.Errorf("copy to %s printed %q, without %q", to, stderr, w)
					}
				}
				if tc.from != "" && strings.Contains(stderr, pushHint) {
					t.Errorf("copy from a directory printed the push hint: %q", stderr)
				}
				checkEmpty(t, to)
			}
		})
	}
}

// TestCopyPlainImages checks that images without a chalkos format are copied as they are. One is a
// KubeVirt containerDisk, whose annotations name the chalkos image on its disk.
func TestCopyPlainImages(t *testing.T) {
	disk := mutate.Annotations(ocitest.Plain(t), map[string]string{
		ociimage.NameAnnotation: "node-kvm", ociimage.RootHashAnnotation: strings.Repeat("cd", 32),
	}).(v1.Image)
	for name, img := range map[string]v1.Image{"plain": ocitest.Plain(t), "containerdisk": disk} {
		t.Run(name, func(t *testing.T) {
			src, dst := ocitest.Registry(t), ocitest.ReferrersRegistry(t)
			from := pinnedRef(t, src+"/x/"+name+":v1", img)
			ocitest.Push(t, img, from)
			dir := filepath.Join(t.TempDir(), "images")
			if status, stdout, stderr := run("copy", "--to", dir, from); status != 0 || stdout != "copied "+from+" to "+dir+"\n" {
				t.Fatalf("copy to the directory = %d, %q, %q", status, stdout, stderr)
			}
			published := pinnedRef(t, "ghcr.io/example/"+name+":v1", img)
			if status, stdout, stderr := run("copy", "--from", dir, "--to", dst, published); status != 0 || stdout != "copied "+published+" to "+dst+"\n" {
				t.Fatalf("copy to the registry = %d, %q, %q", status, stdout, stderr)
			}
			want, err := img.Digest()
			if err != nil {
				t.Fatal(err)
			}
			if d, err := remote.Head(parse(t, dst+"/"+unpinned(published))); err != nil || d.Digest != want {
				t.Errorf("the copy = %+v, %v; want %s", d, err, want)
			}
		})
	}
}

// TestCopyChecksASharedChildOnce copies nested indexes, each of which lists the next one twice.
// copy must handle each manifest once, so its requests grow with the depth and not with the 2^depth
// paths.
func TestCopyChecksASharedChildOnce(t *testing.T) {
	const depth = 12
	idx := mutate.AppendManifests(empty.Index, mutate.IndexAddendum{Add: ocitest.Plain(t)})
	for range depth {
		idx = mutate.AppendManifests(empty.Index, mutate.IndexAddendum{Add: idx}, mutate.IndexAddendum{Add: idx})
	}
	src, manifests := ocitest.CountingRegistry(t)
	if err := remote.WriteIndex(parse(t, src+"/x/nested:v1"), idx); err != nil {
		t.Fatal(err)
	}
	d, err := idx.Digest()
	if err != nil {
		t.Fatal(err)
	}
	manifests.Store(0)
	dir := filepath.Join(t.TempDir(), "images")
	if status, _, stderr := run("copy", "--to", dir, src+"/x/nested:v1@"+d.String()); status != 0 {
		t.Fatalf("copy = %d, %q", status, stderr)
	}
	if n := manifests.Load(); n > 4*(depth+2) {
		t.Errorf("copy made %d manifest requests for %d manifests", n, depth+2)
	}
}

// TestCopyFetchesNoForeignLayer copies a container image with a foreign layer into a directory.
// Such a layer has a URL to fetch it from. Like a push, copy leaves the layer out and never
// requests the URL.
func TestCopyFetchesNoForeignLayer(t *testing.T) {
	var asked atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		asked.Add(1)
		http.NotFound(w, nil)
	}))
	t.Cleanup(srv.Close)
	rootHash := strings.Repeat("cd", 32)
	runnable, err := mutate.Append(ocitest.Runnable(t, "lab-container", rootHash, ocitest.ContainerContract(rootHash)), mutate.Addendum{
		Layer:     static.NewLayer([]byte("foreign"), types.DockerForeignLayer),
		MediaType: types.DockerForeignLayer,
		URLs:      []string{srv.URL + "/layer"},
	})
	if err != nil {
		t.Fatal(err)
	}
	ms := ocitest.Manifests(t, runnable, ocitest.ContractArtifact(t, rootHash, runnable))
	src := ocitest.Registry(t)
	from := pinnedRef(t, src+"/x/lab-container:v1", runnable)
	ocitest.PushManifests(t, ms, from)
	dir := filepath.Join(t.TempDir(), "images")
	if status, _, stderr := run("copy", "--to", dir, from); status != 0 {
		t.Fatalf("copy = %d, %q", status, stderr)
	}
	if n := asked.Load(); n > 0 {
		t.Errorf("copy asked the foreign layer's URL %d times", n)
	}
	checkDirEntries(t, dir, unpinned(from), ms)
}

// TestIndexCopyAndPull joins two images under one tag, copies the index through a directory to
// another registry, and pulls each architecture's image from the copy.
func TestIndexCopyAndPull(t *testing.T) {
	src, dst := ocitest.Registry(t), ocitest.ReferrersRegistry(t)
	repo := src + "/lab/node-metal"
	var refs []string
	for a, root := range map[string]string{"x86-64": strings.Repeat("ab", 32), "arm64": strings.Repeat("cd", 32)} {
		h, c := ocitest.Header(), ocitest.Contract()
		h.Architecture, h.RootHash = a, root
		c.Metadata = ocitest.Metadata("node-metal", h)
		refs = append(refs, ocitest.Push(t, ocitest.Image(t, h, c), repo+":v1-"+a))
	}
	status, stdout, stderr := run(append([]string{"index", repo + ":v1"}, refs...)...)
	if status != 0 || !strings.HasPrefix(stdout, repo+"@sha256:") {
		t.Fatalf("index = %d, %q, %q", status, stdout, stderr)
	}
	_, digest, _ := strings.Cut(strings.TrimSpace(stdout), "@")
	from := repo + ":v1@" + digest
	dir := filepath.Join(t.TempDir(), "images")
	const what = " (index of chalkos images for x86-64, arm64)"
	if status, stdout, stderr := run("copy", "--to", dir, from); status != 0 || stdout != "copied "+from+what+" to "+dir+"\n" {
		t.Fatalf("copy to the directory = %d, %q, %q", status, stdout, stderr)
	}
	published := "ghcr.io/example/node-metal:v1@" + digest
	for _, want := range []string{"copied " + published + what + " to " + dst + "\n", dst + " holds " + published + " already\n"} {
		if status, stdout, stderr := run("copy", "--from", dir, "--to", dst, published); status != 0 || stdout != want {
			t.Fatalf("copy to the registry = %d, %q, %q; want %q", status, stdout, stderr, want)
		}
	}
	if status, stdout, stderr := run("copy", "--to", dir, from); status != 0 || stdout != dir+" holds "+from+" already\n" {
		t.Errorf("copy to the directory again = %d, %q, %q", status, stdout, stderr)
	}
	copied := dst + "/ghcr.io/example/node-metal:v1"
	for _, a := range []string{"x86-64", "arm64"} {
		got, err := ociimage.ReadFor(t.Context(), copied, a, nil)
		if err != nil || got.Header.Architecture != a || !strings.HasSuffix(got.Index, digest) {
			t.Errorf("the copy's image for %s = %+v, %v", a, got, err)
		}
	}
	if status, _, stderr := run("pull", "--arch", "amd64", copied, filepath.Join(t.TempDir(), "out")); status != 2 || !strings.Contains(stderr, "x86-64 or arm64") {
		t.Errorf("pull of an unknown architecture = %d, %q", status, stderr)
	}
	// The store of the test's images is no real one, so the pull fails its check, but names the image.
	arm64, err := ociimage.ReadFor(t.Context(), copied, "arm64", nil)
	if err != nil {
		t.Fatal(err)
	}
	if status, _, stderr := run("pull", "--layout", "--arch", "arm64", copied, filepath.Join(t.TempDir(), "out")); status != 1 || !strings.Contains(stderr, "pull "+arm64.Reference+": its store") {
		t.Errorf("pull of the arm64 image = %d, %q; want it to read %s", status, stderr, arm64.Reference)
	}
}

// TestCopyContainerIndex copies an index of a container image with the image's contract, which the
// index does not name.
func TestCopyContainerIndex(t *testing.T) {
	ms := ocitest.ContainerImage(t, strings.Repeat("cd", 32))
	src, dst := ocitest.Registry(t), ocitest.Registry(t)
	root := ocitest.PushManifests(t, ms, src+"/x/lab-container:v1-x86-64")[0]
	status, stdout, stderr := run("index", src+"/x/lab-container:v1", root)
	if status != 0 {
		t.Fatalf("index = %d, %q", status, stderr)
	}
	_, digest, _ := strings.Cut(strings.TrimSpace(stdout), "@")
	dir := filepath.Join(t.TempDir(), "images")
	from, published := src+"/x/lab-container:v1@"+digest, "ghcr.io/example/lab-container:v1@"+digest
	if status, _, stderr := run("copy", "--to", dir, from); status != 0 {
		t.Fatalf("copy to the directory = %d, %q", status, stderr)
	}
	if status, _, stderr := run("copy", "--from", dir, "--to", dst, published); status != 0 {
		t.Fatalf("copy to the registry = %d, %q", status, stderr)
	}
	if a, err := ociimage.Read(t.Context(), dst+"/ghcr.io/example/lab-container:v1", nil); err != nil || a.ContractReference == "" {
		t.Errorf("the copy = %+v, %v; want it with its contract", a, err)
	}
}

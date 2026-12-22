package ociimage_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"

	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/layout"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/random"
	"github.com/google/go-containerregistry/pkg/v1/remote"

	"github.com/chalkos-dev/chalkos/pkg/ociimage"
	"github.com/chalkos-dev/chalkos/pkg/ociimage/ocitest"
)

// Every supported format has a row in ocitest.FormatImages, which the tests for all formats use.
// This test fails for a format in ociimage.Formats without one.
func TestFormatImagesCoverFormats(t *testing.T) {
	rows := map[ociimage.Format]bool{}
	for _, fi := range ocitest.FormatImages(t) {
		rows[fi.Format] = true
	}
	for _, f := range ociimage.Formats {
		if !rows[f] {
			t.Errorf("ocitest.FormatImages has no image of the %s format", f.Name())
		}
	}
	if len(rows) != len(ociimage.Formats) {
		t.Errorf("ocitest.FormatImages has images of %d formats; ociimage.Formats lists %d", len(rows), len(ociimage.Formats))
	}
}

// Every platform has exactly one format: the one that names it, or else the disk format, including
// for a flavor's own platform.
func TestEveryPlatformHasOneFormat(t *testing.T) {
	want := map[string]ociimage.Format{"metal": ociimage.DiskFormat, "kvm": ociimage.DiskFormat, "a-flavors-own": ociimage.DiskFormat}
	for _, f := range ociimage.Formats {
		for _, platform := range f.Platforms() {
			if other, ok := want[platform]; ok && other != ociimage.DiskFormat {
				t.Errorf("the %s and %s formats both name the platform %s", other.Name(), f.Name(), platform)
			}
			want[platform] = f
		}
	}
	for platform, f := range want {
		if got, err := ociimage.FormatOfPlatform(platform); err != nil || got != f {
			t.Errorf("FormatOfPlatform(%s) = %v, %v; want the %s format", platform, got, err, f.Name())
		}
	}
	if f, err := ociimage.FormatOfPlatform(""); err == nil {
		t.Errorf("FormatOfPlatform of no platform = the %s format", f.Name())
	}
}

// Each format owns the root manifests of its images, and no other format does. NewManifests
// resolves each image through its format.
func TestFormatOf(t *testing.T) {
	images := ocitest.FormatImages(t)
	for _, fi := range images {
		t.Run(fi.Format.Name(), func(t *testing.T) {
			m, err := fi.Image.Root.Manifest()
			if err != nil {
				t.Fatal(err)
			}
			if f, err := ociimage.FormatOf(m); err != nil || f != fi.Format {
				t.Errorf("FormatOf = %v, %v; want the %s format", f, err, fi.Format.Name())
			}
			for _, other := range images {
				if other.Format != fi.Format && other.Format.Owns(m) {
					t.Errorf("the %s format owns an image of the %s format", other.Format.Name(), fi.Format.Name())
				}
			}
			if fi.Image.Format != fi.Format || fi.Image.Header.Platform != fi.Platform {
				t.Errorf("NewManifests = an image of the %s format on %s", fi.Image.Format.Name(), fi.Image.Header.Platform)
			}
		})
	}
}

// FormatOf refuses a plain image with ErrNotChalkos, and a chalkos manifest of no supported format
// with another error. Both errors list every supported format.
func TestFormatOfRefuses(t *testing.T) {
	plain, err := random.Image(16, 1)
	if err != nil {
		t.Fatal(err)
	}
	pm, err := plain.Manifest()
	if err != nil {
		t.Fatal(err)
	}
	future := &v1.Manifest{SchemaVersion: 2, ArtifactType: "application/vnd.chalkos.image.v2"}
	for name, c := range map[string]struct {
		m          *v1.Manifest
		notChalkos bool
		want       string
	}{
		"plain":  {pm, true, "it is no chalkos image: its manifest names no chalkos artifact type or dev.chalkos.image.format annotation"},
		"future": {future, false, `of the artifact type "application/vnd.chalkos.image.v2"`},
	} {
		_, err := ociimage.FormatOf(c.m)
		if err == nil || errors.Is(err, ociimage.ErrNotChalkos) != c.notChalkos || !strings.Contains(err.Error(), c.want) {
			t.Errorf("FormatOf(%s) = %v, want %q", name, err, c.want)
			continue
		}
		for _, f := range ociimage.Formats {
			if !strings.Contains(err.Error(), f.Name()+" ("+f.Describe()+")") {
				t.Errorf("FormatOf(%s) = %v, which does not name the %s format", name, err, f.Name())
			}
		}
	}
}

// A KubeVirt containerDisk has the same annotations for the image on its disk as a container
// image's runnable manifest, but no format annotation. FormatOf treats it as a plain image.
func TestFormatOfAContainerDisk(t *testing.T) {
	disk := ocitest.Plain(t)
	disk = mutate.Annotations(disk, map[string]string{
		ociimage.NameAnnotation: "node-kvm", ociimage.RootHashAnnotation: strings.Repeat("cd", 32),
	}).(v1.Image)
	m, err := disk.Manifest()
	if err != nil {
		t.Fatal(err)
	}
	if f, err := ociimage.FormatOf(m); !errors.Is(err, ociimage.ErrNotChalkos) {
		t.Errorf("FormatOf(containerDisk) = %v, %v; want ErrNotChalkos", f, err)
	}
}

// Resolve refuses an image whose header has a platform of another format.
func TestResolveRefusesAnotherFormatsPlatform(t *testing.T) {
	h := ocitest.Header()
	h.Platform = "container"
	c := ocitest.Contract()
	c.Metadata = ocitest.Metadata("node-metal", h)
	_, err := ociimage.NewManifests(context.Background(), ocitest.Image(t, h, c))
	if err == nil || !strings.Contains(err.Error(), "it is an image of the disk format, but its header names the platform container") {
		t.Errorf("NewManifests = %v", err)
	}
	kvm := ocitest.ContainerHeader(strings.Repeat("cd", 32))
	kvm.Platform = "kvm"
	contract := ocitest.ContainerContract(kvm.RootHash)
	contract.Metadata = ocitest.Metadata("lab-container", kvm)
	runnable := ocitest.Runnable(t, "lab-container", kvm.RootHash, contract)
	data, err := contract.Tar()
	if err != nil {
		t.Fatal(err)
	}
	cimg, err := ociimage.BuildContract(kvm, nil, ociimage.BytesBlob(ociimage.ContractType, data), ocitest.DescriptorOf(t, runnable))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ociimage.NewManifests(context.Background(), runnable, cimg); err == nil ||
		!strings.Contains(err.Error(), "it is an image of the container format, but its header names the platform kvm, whose images the disk format stores") {
		t.Errorf("NewManifests(container on kvm) = %v", err)
	}
}

// Read resolves an image of each format, pushed by tag, through its format. The test checks the
// root's reference, the contract's reference and the header, on registries with and without the
// referrers API.
func TestReadEveryFormat(t *testing.T) {
	for kind, host := range ocitest.Registries(t) {
		for _, fi := range ocitest.FormatImages(t) {
			t.Run(kind+"/"+fi.Format.Name(), func(t *testing.T) {
				ref := host + "/x/" + fi.Format.Name() + ":v1"
				pinned := ocitest.PushManifests(t, fi.Image, ref)
				a, err := ociimage.Read(context.Background(), ref, nil)
				if err != nil {
					t.Fatal(err)
				}
				wantContract := ""
				if len(pinned) > 1 {
					wantContract = pinned[1]
				}
				if a.Format != fi.Format || a.Reference != pinned[0] || a.ContractReference != wantContract || a.Header != fi.Image.Header {
					t.Errorf("Read = the %s format, %s, %q, %+v", a.Format.Name(), a.Reference, a.ContractReference, a.Header)
				}
			})
		}
	}
}

// The layout of every format's image reads back as the same image in that format, with its root
// first in index.json.
func TestLayoutEveryFormat(t *testing.T) {
	for _, fi := range ocitest.FormatImages(t) {
		t.Run(fi.Format.Name(), func(t *testing.T) {
			out := filepath.Join(t.TempDir(), "oci")
			root, err := ociimage.WriteLayout(context.Background(), fi.Image, out)
			if err != nil {
				t.Fatal(err)
			}
			ms, err := ociimage.ReadLayout(context.Background(), out)
			if err != nil {
				t.Fatal(err)
			}
			want, _ := fi.Image.Descriptors()
			got, _ := ms.Descriptors()
			if ms.Format != fi.Format || root != want[0].Digest || !reflect.DeepEqual(got, want) {
				t.Errorf("ReadLayout = the %s format, %v; want %v", ms.Format.Name(), got, want)
			}
		})
	}
}

// Push writes each manifest by digest, the root first, and the tag last. On a registry without the
// referrers API, each referrer's fallback tag follows it directly. With the API there are no
// fallback tags.
func TestPushEveryFormat(t *testing.T) {
	for kind, registryWith := range ocitest.RegistryKinds {
		for _, fi := range ocitest.FormatImages(t) {
			t.Run(kind+"/"+fi.Format.Name(), func(t *testing.T) {
				var mu sync.Mutex
				var puts []string
				host := registryWith(t, func(_ http.ResponseWriter, r *http.Request) bool {
					if r.Method == http.MethodPut && strings.Contains(r.URL.Path, "/manifests/") {
						mu.Lock()
						puts = append(puts, r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:])
						mu.Unlock()
					}
					return false
				})
				ref := host + "/x/" + fi.Format.Name() + ":v1"
				pinned, err := ociimage.Push(context.Background(), fi.Image, ref, ocitest.Source(t, ref))
				if err != nil {
					t.Fatal(err)
				}
				descs, _ := fi.Image.Descriptors()
				want := []string{descs[0].Digest.String()}
				for _, d := range descs[1:] {
					want = append(want, d.Digest.String())
					if kind == "fallback tag" {
						want = append(want, "sha256-"+descs[0].Digest.Hex)
					}
				}
				want = append(want, "v1")
				mu.Lock()
				defer mu.Unlock()
				if !slices.Equal(puts, want) || pinned != host+"/x/"+fi.Format.Name()+"@"+descs[0].Digest.String() {
					t.Errorf("Push = %s with the manifest PUTs %v; want %v", pinned, puts, want)
				}
			})
		}
	}
}

// Referred returns true once every manifest of the image is pushed, on registries with and without
// the referrers API. While only the root is there, it returns false, unless the format has no
// referrers.
func TestReferredEveryFormat(t *testing.T) {
	ctx := context.Background()
	for kind, host := range ocitest.Registries(t) {
		for _, fi := range ocitest.FormatImages(t) {
			t.Run(kind+"/"+fi.Format.Name(), func(t *testing.T) {
				ref := host + "/x/" + fi.Format.Name() + ":v1"
				r, err := ociimage.ParseReference(ref)
				if err != nil {
					t.Fatal(err)
				}
				r, opts, err := ociimage.Remote(r, ocitest.Source(t, ref))
				if err != nil {
					t.Fatal(err)
				}
				s := ociimage.RemoteStore(r.Context(), opts)
				ocitest.Push(t, fi.Image.Root, ref)
				if got, err := fi.Image.Referred(ctx, s); err != nil || got != (len(fi.Image.Referrers) == 0) {
					t.Errorf("Referred with the root alone = %v, %v", got, err)
				}
				ocitest.PushManifests(t, fi.Image, ref)
				if got, err := fi.Image.Referred(ctx, s); err != nil || !got {
					t.Errorf("Referred with every manifest = %v, %v", got, err)
				}
				// A referrer whose layer or manifest was deleted after it was listed counts as
				// missing.
				descs, _ := fi.Image.Descriptors()
				for _, img := range fi.Image.Referrers {
					m, _ := img.Manifest()
					for _, l := range m.Layers {
						req, _ := http.NewRequestWithContext(ctx, http.MethodDelete, "http://"+host+"/v2/x/"+fi.Format.Name()+"/blobs/"+l.Digest.String(), nil)
						resp, err := http.DefaultClient.Do(req)
						if err != nil || resp.StatusCode != http.StatusAccepted {
							t.Fatalf("delete the layer %s = %v, %v", l.Digest, resp, err)
						}
						resp.Body.Close()
						if got, err := fi.Image.Referred(ctx, s); err != nil || got {
							t.Errorf("Referred without the layer %s = %v, %v", l.Digest, got, err)
						}
						ocitest.PushManifests(t, fi.Image, ref)
					}
				}
				for _, d := range descs[1:] {
					if err := remote.Delete(r.Context().Digest(d.Digest.String()), opts...); err != nil {
						t.Fatal(err)
					}
					if got, err := fi.Image.Referred(ctx, s); err != nil || got {
						t.Errorf("Referred without the manifest %s = %v, %v", d.Digest, got, err)
					}
				}
			})
		}
	}
}

// ReadLayout refuses a layout whose index.json lists other manifests than the image's format
// requires, lists them in another order, or lists one too many.
func TestReadLayoutRefusesOtherEntries(t *testing.T) {
	for _, fi := range ocitest.FormatImages(t) {
		t.Run(fi.Format.Name(), func(t *testing.T) {
			out := filepath.Join(t.TempDir(), "oci")
			if _, err := ociimage.WriteLayout(context.Background(), fi.Image, out); err != nil {
				t.Fatal(err)
			}
			p, err := layout.FromPath(out)
			if err != nil {
				t.Fatal(err)
			}
			extra, err := random.Image(16, 1)
			if err != nil {
				t.Fatal(err)
			}
			if err := p.AppendImage(extra); err != nil {
				t.Fatal(err)
			}
			descs, _ := fi.Image.Descriptors()
			want := fmt.Sprintf("names %d manifests in its index.json", len(descs)+1)
			if _, err := ociimage.ReadLayout(context.Background(), out); err == nil || !strings.Contains(err.Error(), want) ||
				!strings.Contains(err.Error(), fmt.Sprintf("an image of the %s format names %d", fi.Format.Name(), len(descs))) {
				t.Errorf("ReadLayout = %v, want %q", err, want)
			}
		})
	}
}

// A manifest may list the same layer twice, if two layers of an image have the same content.
// FillLayout writes and checks the blob once and keeps both entries in the manifest.
func TestFillLayoutWritesARepeatedLayerOnce(t *testing.T) {
	plain := ocitest.Plain(t)
	layers, err := plain.Layers()
	if err != nil {
		t.Fatal(err)
	}
	img, err := mutate.AppendLayers(plain, layers[0])
	if err != nil {
		t.Fatal(err)
	}
	tmp := t.TempDir()
	if _, err := ociimage.FillLayout(context.Background(), &ociimage.Manifests{Format: ociimage.ContainerFormat, Root: img}, tmp); err != nil {
		t.Fatal(err)
	}
	m, err := img.Manifest()
	if err != nil {
		t.Fatal(err)
	}
	if len(m.Layers) != 3 || m.Layers[0].Digest != m.Layers[2].Digest {
		t.Errorf("the manifest lists %v", m.Layers)
	}
}

// indexOf returns the index manifest of the layout in dir.
func indexOf(t *testing.T, dir string) *v1.IndexManifest {
	t.Helper()
	idx, err := layout.ImageIndexFromPath(dir)
	if err != nil {
		t.Fatal(err)
	}
	im, err := idx.IndexManifest()
	if err != nil {
		t.Fatal(err)
	}
	return im
}

// AppendLayout adds an image of each format to a layout that contains another image. It adds the
// root's entry with its annotations and then the referrers', each once, and LayoutStore can resolve
// the image there. If the layout already contains the image it adds nothing. A deleted referrer
// manifest is written again.
func TestAppendLayoutEveryFormat(t *testing.T) {
	ctx := context.Background()
	for _, fi := range ocitest.FormatImages(t) {
		t.Run(fi.Format.Name(), func(t *testing.T) {
			dir := t.TempDir()
			p, err := layout.Write(dir, empty.Index)
			if err != nil {
				t.Fatal(err)
			}
			other, err := random.Image(16, 1)
			if err != nil {
				t.Fatal(err)
			}
			if err := p.AppendImage(other); err != nil {
				t.Fatal(err)
			}
			want, _ := fi.Image.Descriptors()
			for i, name := range []string{"a", "a", "b"} {
				added, err := ociimage.AppendLayout(ctx, fi.Image, dir, map[string]string{"name": name})
				if err != nil || added != (i != 1) {
					t.Fatalf("AppendLayout %d (%s) = %v, %v", i+1, name, added, err)
				}
			}
			im := indexOf(t, dir)
			var got []string
			for _, d := range im.Manifests[1:] {
				got = append(got, d.Digest.String()+" "+d.ArtifactType+" "+d.Annotations["name"])
			}
			wantEntries := []string{want[0].Digest.String() + " " + want[0].ArtifactType + " a"}
			for _, d := range want[1:] {
				wantEntries = append(wantEntries, d.Digest.String()+" "+d.ArtifactType+" ")
			}
			wantEntries = append(wantEntries, want[0].Digest.String()+" "+want[0].ArtifactType+" b")
			if !slices.Equal(got, wantEntries) {
				t.Errorf("index.json names %q after the other image, want %q", got, wantEntries)
			}
			if fi, err := os.Stat(filepath.Join(dir, "index.json")); err != nil || fi.Mode().Perm() != 0o644 {
				t.Errorf("index.json = %v, %v; want the mode 0644", fi, err)
			}
			idx, err := layout.ImageIndexFromPath(dir)
			if err != nil {
				t.Fatal(err)
			}
			ms, err := ociimage.Resolve(ctx, ociimage.LayoutStore(idx), fi.Image.Root)
			if err != nil {
				t.Fatal(err)
			}
			if d, _ := ms.Descriptors(); !slices.EqualFunc(d, want, func(a, b v1.Descriptor) bool { return a.Digest == b.Digest }) {
				t.Errorf("Resolve in the layout = %v, want %v", d, want)
			}
			// A manifest, config or layer that was deleted from the layout is written again.
			var blobs []v1.Hash
			for _, img := range fi.Image.All() {
				m, _ := img.Manifest()
				d, _ := img.Digest()
				blobs = append(blobs, d, m.Config.Digest)
				for _, l := range m.Layers {
					blobs = append(blobs, l.Digest)
				}
			}
			for _, d := range blobs {
				blob := filepath.Join(dir, "blobs", "sha256", d.Hex)
				if err := os.Remove(blob); err != nil {
					t.Fatal(err)
				}
				if added, err := ociimage.AppendLayout(ctx, fi.Image, dir, map[string]string{"name": "a"}); err != nil || !added {
					t.Errorf("AppendLayout without the blob %s = %v, %v", d, added, err)
				}
				if _, err := os.Stat(blob); err != nil || len(indexOf(t, dir).Manifests) != len(im.Manifests) {
					t.Errorf("AppendLayout wrote the blob %s: %v, and named %d manifests, want %d", d, err, len(indexOf(t, dir).Manifests), len(im.Manifests))
				}
			}
		})
	}
}

// LayoutStore skips a contract entry it cannot read if it finds another contract for the image. If
// it finds none, it returns the entry's error.
func TestLayoutStoreReferrersPassOverUnreadable(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	if _, err := layout.Write(dir, empty.Index); err != nil {
		t.Fatal(err)
	}
	a, b := ocitest.ContainerImage(t, strings.Repeat("ab", 32)), ocitest.ContainerImage(t, strings.Repeat("cd", 32))
	for _, ms := range []*ociimage.Manifests{a, b} {
		if _, err := ociimage.AppendLayout(ctx, ms, dir, nil); err != nil {
			t.Fatal(err)
		}
	}
	broken, _ := b.Referrers[0].Digest()
	if err := os.Remove(filepath.Join(dir, "blobs", "sha256", broken.Hex)); err != nil {
		t.Fatal(err)
	}
	idx, err := layout.ImageIndexFromPath(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ociimage.Resolve(ctx, ociimage.LayoutStore(idx), a.Root); err != nil {
		t.Errorf("Resolve of the image with its contract = %v", err)
	}
	if _, err := ociimage.Resolve(ctx, ociimage.LayoutStore(idx), b.Root); err == nil || !strings.Contains(err.Error(), "its index.json entry "+broken.String()) {
		t.Errorf("Resolve of the image without its contract = %v", err)
	}
}

// hookImage is an image that runs hook once, when the content of a layer is first opened.
type hookImage struct {
	v1.Image
	hook *sync.Once
	run  func()
}

func (h hookImage) LayerByDigest(d v1.Hash) (v1.Layer, error) {
	l, err := h.Image.LayerByDigest(d)
	return hookLayer{l, h}, err
}

type hookLayer struct {
	v1.Layer
	h hookImage
}

func (l hookLayer) Compressed() (io.ReadCloser, error) {
	l.h.hook.Do(l.h.run)
	return l.Layer.Compressed()
}

// Two concurrent AppendLayouts into one layout keep both images' entries, even if one commits its
// entries while the other writes its blobs.
func TestAppendLayoutKeepsAConcurrentAppend(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	if _, err := layout.Write(dir, empty.Index); err != nil {
		t.Fatal(err)
	}
	b := &ociimage.Manifests{Format: ociimage.ContainerFormat, Root: ocitest.Plain(t)}
	a := &ociimage.Manifests{Format: ociimage.ContainerFormat, Root: hookImage{Image: ocitest.Plain(t), hook: &sync.Once{}, run: func() {
		if _, err := ociimage.AppendLayout(ctx, b, dir, map[string]string{"name": "b"}); err != nil {
			t.Error(err)
		}
	}}}
	if _, err := ociimage.AppendLayout(ctx, a, dir, map[string]string{"name": "a"}); err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, d := range indexOf(t, dir).Manifests {
		names = append(names, d.Annotations["name"])
	}
	if !slices.Equal(names, []string{"b", "a"}) {
		t.Errorf("index.json names %q, want b and a", names)
	}
}

// A copy of a referrer's manifest by its own digest writes an index entry without the artifact
// type. AppendLayout adds the type to that entry, so that LayoutStore finds the referrer.
func TestAppendLayoutGivesAReferrerItsArtifactType(t *testing.T) {
	ctx := context.Background()
	ms := ocitest.ContainerImage(t, strings.Repeat("cd", 32))
	dir := t.TempDir()
	p, err := layout.Write(dir, empty.Index)
	if err != nil {
		t.Fatal(err)
	}
	if err := ociimage.WriteImage(ctx, dir, ms.Referrers[0]); err != nil {
		t.Fatal(err)
	}
	descs, _ := ms.Descriptors()
	bare := descs[1]
	bare.ArtifactType = ""
	if err := p.AppendDescriptor(bare); err != nil {
		t.Fatal(err)
	}
	if added, err := ociimage.AppendLayout(ctx, ms, dir, nil); err != nil || !added {
		t.Fatalf("AppendLayout = %v, %v", added, err)
	}
	im := indexOf(t, dir)
	if len(im.Manifests) != 2 || im.Manifests[0].Digest != descs[1].Digest || im.Manifests[0].ArtifactType != ociimage.ContractArtifactType {
		t.Errorf("index.json = %+v", im.Manifests)
	}
	idx, err := layout.ImageIndexFromPath(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ociimage.Resolve(ctx, ociimage.LayoutStore(idx), ms.Root); err != nil {
		t.Errorf("Resolve in the layout = %v", err)
	}
}

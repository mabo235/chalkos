package ociimage_test

import (
	"strings"
	"testing"

	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/remote"

	"github.com/chalkos-dev/chalkos/pkg/ociimage"
	"github.com/chalkos-dev/chalkos/pkg/ociimage/ocitest"
)

// imageFor returns the image node-metal for the architecture, after edit has changed its header.
func imageFor(t *testing.T, architecture string, edit func(*ociimage.Header)) v1.Image {
	t.Helper()
	h, c := ocitest.Header(), ocitest.Contract()
	h.Architecture = architecture
	h.RootHash = strings.Repeat(map[string]string{"x86-64": "ab", "arm64": "cd"}[architecture], 32)
	if edit != nil {
		edit(&h)
	}
	c.Metadata = ocitest.Metadata("node-metal", h)
	return ocitest.Image(t, h, c)
}

// TestIndex joins the images of two architectures under one tag. Reading the tag, or the index by
// digest, returns the image of the requested architecture with the digest it was pushed with.
func TestIndex(t *testing.T) {
	repo := ocitest.Registry(t) + "/lab/node-metal"
	src := ocitest.Source(t, repo+":v1")
	pushed := map[string]string{}
	for _, a := range []string{"x86-64", "arm64"} {
		pushed[a] = ocitest.Push(t, imageFor(t, a, nil), repo+":v1-"+a)
	}
	index, err := ociimage.PushIndex(t.Context(), repo+":v1", []string{repo + ":v1-x86-64", pushed["arm64"]}, src)
	if err != nil {
		t.Fatal(err)
	}
	again, err := ociimage.PushIndex(t.Context(), repo+":v1", []string{pushed["arm64"], pushed["x86-64"]}, src)
	if err != nil || again != index {
		t.Errorf("the index of the images in another order = %s, %v; want %s", again, err, index)
	}
	for _, ref := range []string{repo + ":v1", index} {
		for a, want := range pushed {
			got, err := ociimage.ReadFor(t.Context(), ref, a, nil)
			if err != nil {
				t.Errorf("ReadFor(%s, %s): %v", ref, a, err)
				continue
			}
			if got.Reference != want || got.Index != index || got.Header.Architecture != a {
				t.Errorf("ReadFor(%s, %s) = %s of %s for %s; want %s of %s", ref, a, got.Reference, got.Index, got.Header.Architecture, want, index)
			}
		}
	}
	if a, err := ociimage.Read(t.Context(), index, nil); err != nil || a.Reference != pushed["x86-64"] {
		t.Errorf("Read(%s) = %+v, %v; want %s", index, a, err, pushed["x86-64"])
	}
	// A reference to a single image returns that image, whatever the architecture.
	if a, err := ociimage.ReadFor(t.Context(), pushed["arm64"], "x86-64", nil); err != nil || a.Reference != pushed["arm64"] || a.Index != "" {
		t.Errorf("ReadFor(%s, x86-64) = %+v, %v", pushed["arm64"], a, err)
	}
}

// TestReadRefusesIndex checks that ReadFor refuses an index without exactly one image for the
// architecture, and an index whose entry has another architecture than its image.
func TestReadRefusesIndex(t *testing.T) {
	repo := ocitest.Registry(t) + "/lab/node-metal"
	arm64, amd64 := imageFor(t, "arm64", nil), imageFor(t, "x86-64", nil)
	other := imageFor(t, "arm64", func(h *ociimage.Header) { h.Tag = "v2" })
	entry := func(img v1.Image, goarch string) mutate.IndexAddendum {
		return mutate.IndexAddendum{Add: img, Descriptor: v1.Descriptor{Platform: &v1.Platform{OS: "linux", Architecture: goarch}}}
	}
	for title, tc := range map[string]struct {
		entries []mutate.IndexAddendum
		arch    string
		want    string
	}{
		"missing":      {[]mutate.IndexAddendum{entry(amd64, "amd64")}, "arm64", "its index holds no image for arm64, only for x86-64"},
		"no platforms": {[]mutate.IndexAddendum{{Add: amd64}}, "x86-64", "its index holds no image for an architecture chalkos supports"},
		"two":          {[]mutate.IndexAddendum{entry(arm64, "arm64"), entry(other, "arm64")}, "arm64", "its index holds 2 images for arm64"},
		"mislabelled":  {[]mutate.IndexAddendum{entry(amd64, "arm64")}, "arm64", "its index names an image for arm64 that is built for x86-64"},
		"unknown":      {[]mutate.IndexAddendum{entry(amd64, "amd64")}, "riscv64", `chalkos builds no images for the architecture "riscv64"`},
	} {
		t.Run(title, func(t *testing.T) {
			ref := repo + ":" + strings.ReplaceAll(title, " ", "-")
			r, err := name.ParseReference(ref)
			if err != nil {
				t.Fatal(err)
			}
			if err := remote.WriteIndex(r, mutate.AppendManifests(empty.Index, tc.entries...)); err != nil {
				t.Fatal(err)
			}
			if _, err := ociimage.ReadFor(t.Context(), ref, tc.arch, nil); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("ReadFor = %v, want %q", err, tc.want)
			}
		})
	}
}

// TestPushIndexRefuses checks that PushIndex refuses images that do not belong in one index, and
// does not push the tag.
func TestPushIndexRefuses(t *testing.T) {
	host := ocitest.Registry(t)
	repo := host + "/lab/node-metal"
	src := ocitest.Source(t, repo+":v1")
	amd64 := ocitest.Push(t, imageFor(t, "x86-64", nil), repo+":amd64")
	arm64 := ocitest.Push(t, imageFor(t, "arm64", nil), repo+":arm64")
	newer := ocitest.Push(t, imageFor(t, "arm64", func(h *ociimage.Header) { h.Revision = "b2" }), repo+":newer")
	elsewhere := ocitest.Push(t, imageFor(t, "arm64", nil), host+"/lab/other:arm64")
	if _, err := ociimage.PushIndex(t.Context(), repo+":nested", []string{amd64}, src); err != nil {
		t.Fatal(err)
	}
	for title, tc := range map[string]struct {
		ref    string
		images []string
		want   string
	}{
		"a digest":           {amd64, []string{amd64, arm64}, "name it by a tag"},
		"no image":           {repo + ":v1", nil, "it needs at least one image"},
		"one architecture":   {repo + ":v1", []string{amd64, repo + ":amd64"}, "are both built for x86-64"},
		"another revision":   {repo + ":v1", []string{amd64, newer}, "the revision is"},
		"another repository": {repo + ":v1", []string{amd64, elsewhere}, "is in another repository"},
		"an index":           {repo + ":v1", []string{repo + ":nested"}, "not an image manifest"},
	} {
		t.Run(title, func(t *testing.T) {
			if _, err := ociimage.PushIndex(t.Context(), tc.ref, tc.images, src); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("PushIndex = %v, want %q", err, tc.want)
			}
		})
	}
	if _, err := ociimage.Read(t.Context(), repo+":v1", nil); err == nil {
		t.Error("a refused index was tagged")
	}
}

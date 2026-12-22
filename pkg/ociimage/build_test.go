package ociimage_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"

	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/types"

	"github.com/chalkos-dev/chalkos/pkg/image/imagetest"
	"github.com/chalkos-dev/chalkos/pkg/ociimage"
	"github.com/chalkos-dev/chalkos/pkg/ociimage/ocitest"
)

func TestMain(m *testing.M) {
	ocitest.RunStream()
	os.Exit(m.Run())
}

// builds returns a build for each format, as an image's oci attribute passes it to chalkbuild oci.
func builds(t *testing.T) map[ociimage.Format]ociimage.Build {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "node-metal")
	imagetest.WriteDir(t, dir, imagetest.Image{Name: "node-metal", Platform: "metal", Seed: "1"})
	return map[ociimage.Format]ociimage.Build{
		ociimage.DiskFormat:      {Dir: dir},
		ociimage.ContainerFormat: ocitest.ContainerBuild(t, strings.Repeat("ab", 32)),
	}
}

// Every format writes a layout that reads back as an image of that format. Writing the same build
// again gives the same manifests, including the contract's digest.
func TestWriteBuildLayoutEveryFormat(t *testing.T) {
	bs := builds(t)
	for _, f := range ociimage.Formats {
		b, ok := bs[f]
		if !ok {
			t.Errorf("builds has no build of the %s format", f.Name())
			continue
		}
		t.Run(f.Name(), func(t *testing.T) {
			t.Parallel()
			out := filepath.Join(t.TempDir(), "oci")
			descs, err := ociimage.WriteBuildLayout(context.Background(), b, out)
			if err != nil {
				t.Fatal(err)
			}
			ms := ocitest.ReadLayout(t, out)
			if ms.Format != f {
				t.Errorf("the layout is of the %s format", ms.Format.Name())
			}
			if want, err := ms.Descriptors(); err != nil || !slices.EqualFunc(descs, want, sameDescriptor) {
				t.Errorf("WriteBuildLayout = %v; the layout names %v, %v", descs, want, err)
			}
			again := filepath.Join(t.TempDir(), "oci")
			descs2, err := ociimage.WriteBuildLayout(context.Background(), b, again)
			if err != nil || !slices.EqualFunc(descs, descs2, sameDescriptor) {
				t.Errorf("a second layout = %v, %v; want %v", descs2, err, descs)
			}
			if d := ocitest.ReadLayout(t, again).ContractDigest; d != ms.ContractDigest {
				t.Errorf("a second layout's contract is %s, not %s", d, ms.ContractDigest)
			}
		})
	}
}

// sameDescriptor reports whether two descriptors refer to the same manifest.
func sameDescriptor(a, b v1.Descriptor) bool {
	return a.Digest == b.Digest && a.Size == b.Size && a.ArtifactType == b.ArtifactType
}

// The layout of a container build has the runnable image first, with gzip layers, the config as the
// stream wrote it, and the image's annotations. The contract artifact follows.
func TestContainerBuildLayout(t *testing.T) {
	t.Parallel()
	root := strings.Repeat("ab", 32)
	out := filepath.Join(t.TempDir(), "oci")
	if _, err := ociimage.WriteBuildLayout(context.Background(), ocitest.ContainerBuild(t, root), out); err != nil {
		t.Fatal(err)
	}
	ms := ocitest.ReadLayout(t, out)
	m, err := ms.Root.Manifest()
	if err != nil {
		t.Fatal(err)
	}
	if len(m.Layers) != 2 || m.Layers[0].MediaType != types.OCILayer || m.Config.MediaType != types.OCIConfigJSON ||
		m.Annotations[ociimage.RootHashAnnotation] != root || m.Annotations[ociimage.NameAnnotation] != "lab-container" ||
		m.Annotations[ociimage.FormatAnnotation] != "container" || m.Annotations[ociimage.ContractAnnotation] != ms.ContractDigest.String() {
		t.Errorf("runnable manifest = %+v", m)
	}
	cf, err := ms.Root.ConfigFile()
	if err != nil {
		t.Fatal(err)
	}
	if cf.Config.Labels[ociimage.RootHashAnnotation] != root || cf.Architecture != "amd64" {
		t.Errorf("runnable config = %+v", cf)
	}
	layers, err := ms.Root.Layers()
	if err != nil {
		t.Fatal(err)
	}
	u, err := layers[1].Uncompressed()
	if err != nil {
		t.Fatal(err)
	}
	data, err := io.ReadAll(u)
	if err != nil || !bytes.Contains(data, []byte("ID=chalkos")) {
		t.Errorf("layer 2 does not hold os-release: %v", err)
	}
	if ms.Header != ocitest.ContainerHeader(root) {
		t.Errorf("header = %+v", ms.Header)
	}
	cm, err := ms.Referrers[0].Manifest()
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := cm.Annotations[ociimage.ContractAnnotation]; ok || cm.Annotations[ociimage.RootHashAnnotation] != root {
		t.Errorf("contract manifest's annotations = %v", cm.Annotations)
	}
}

// refused fails the test unless WriteBuildLayout fails for b with an error that contains want and
// leaves no layout behind.
func refused(t *testing.T, b ociimage.Build, want string) error {
	t.Helper()
	out := filepath.Join(t.TempDir(), "oci")
	_, err := ociimage.WriteBuildLayout(context.Background(), b, out)
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("WriteBuildLayout = %v, want %q", err, want)
	}
	if _, err := os.Stat(out); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("WriteBuildLayout left %s: %v", out, err)
	}
	return err
}

// Each format requires all the inputs it takes and refuses every other one.
func TestWriteBuildLayoutInputs(t *testing.T) {
	bs := builds(t)
	for _, f := range ociimage.Formats {
		for _, in := range ociimage.BuildInputs {
			b := bs[f]
			b.Inputs = maps.Clone(b.Inputs)
			if slices.Contains(f.BuildInputs(), in) {
				delete(b.Inputs, in)
				err := refused(t, b, "the "+f.Name()+" format's build needs its "+string(in))
				var missing *ociimage.MissingInputError
				if !errors.As(err, &missing) || missing.Input != in {
					t.Errorf("the %s format without its %s = %v, no MissingInputError", f.Name(), in, err)
				}
			} else {
				if b.Inputs == nil {
					b.Inputs = map[ociimage.BuildInput]string{}
				}
				b.Inputs[in] = "/nonexistent"
				refused(t, b, "the "+f.Name()+" format's build takes no "+string(in))
			}
		}
	}
	refused(t, ociimage.Build{Dir: filepath.Dir(bs[ociimage.ContainerFormat].Dir)}, "holds no metadata.json")
}

// WriteBuildLayout refuses a stream that fails, whose archive does not match the image in its
// directory, or whose archive is an image chalkbuild cannot write. It leaves no layout behind.
func TestWriteBuildLayoutChecksTheStream(t *testing.T) {
	root := strings.Repeat("ab", 32)
	for name, c := range map[string]struct {
		archive []byte
		want    string
	}{
		"diff ID": {ocitest.StreamArchive(t, root, func(config, _ map[string]any) {
			config["rootfs"].(map[string]any)["diff_ids"].([]string)[1] = "sha256:" + strings.Repeat("0", 64)
		}), "the stream's config names the diff ID sha256:000"},
		"missing layer": {ocitest.StreamArchive(t, root, func(_, manifest map[string]any) {
			manifest["Layers"].([]string)[1] = "missing/layer.tar"
		}), "the stream holds no layer missing/layer.tar"},
		"architecture": {ocitest.StreamArchive(t, root, func(config, _ map[string]any) { config["architecture"] = "riscv64" }),
			`the runnable image's config names the architecture "riscv64"`},
		"no labels": {ocitest.StreamArchive(t, root, func(config, _ map[string]any) { delete(config["config"].(map[string]any), "Labels") }),
			`the runnable image's config labels it dev.chalkos.image.name "", but metadata.json names "lab-container"`},
		"another image": {ocitest.StreamArchive(t, strings.Repeat("cd", 32), nil),
			`the runnable image's config labels it dev.chalkos.image.root-hash "` + strings.Repeat("cd", 32) + `", but metadata.json names "` + root + `"`},
		"no archive": {bytes.Repeat([]byte("x"), 1024), "the stream: archive/tar: invalid tar header"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			refused(t, ocitest.ContainerBuildOf(t, root, c.archive), c.want)
		})
	}
	t.Run("failing", func(t *testing.T) {
		t.Parallel()
		b := ocitest.ContainerBuild(t, root)
		if err := os.Remove(filepath.Join(filepath.Dir(b.Dir), "archive.tar")); err != nil {
			t.Fatal(err)
		}
		err := refused(t, b, "exit status 1: open ")
		if err != nil && strings.HasSuffix(err.Error(), ": ") {
			t.Errorf("the error ends in a colon: %v", err)
		}
	})
}

// Ending the context stops a stream that writes nothing.
func TestWriteBuildLayoutStopsTheStream(t *testing.T) {
	t.Parallel()
	b := ocitest.ContainerBuild(t, strings.Repeat("ab", 32))
	// The stream blocks while reading its archive, a FIFO, until it is killed.
	fifo := filepath.Join(filepath.Dir(b.Dir), "archive.tar")
	if err := os.Remove(fifo); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	out := filepath.Join(t.TempDir(), "oci")
	go func() {
		_, err := ociimage.WriteBuildLayout(ctx, b, out)
		done <- err
	}()
	// Opening the FIFO for writing returns once the stream has opened it for reading. The stream is
	// then running.
	w, err := os.OpenFile(fifo, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	cancel()
	if err := <-done; err == nil || !strings.Contains(err.Error(), "signal: killed") {
		t.Errorf("WriteBuildLayout of a cancelled build = %v", err)
	}
	if _, err := os.Stat(out); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the cancelled build left %s: %v", out, err)
	}
}

// A stream's error only includes the end of its standard error.
func TestStreamStderrTail(t *testing.T) {
	tl := ociimage.Tail(4)
	for _, p := range []string{"ab", "cdef", "g"} {
		if n, err := tl.Write([]byte(p)); n != len(p) || err != nil {
			t.Fatalf("Write(%q) = %d, %v", p, n, err)
		}
	}
	if got := tl.String(); got != "defg" {
		t.Errorf("the tail is %q, not defg", got)
	}
}

// A stream may write more after the archive's end, such as padding, and more than a pipe can hold.
// It still exits, because WriteBuildLayout reads it to its end.
func TestWriteBuildLayoutReadsTheStreamToItsEnd(t *testing.T) {
	t.Parallel()
	root := strings.Repeat("ab", 32)
	archive := append(ocitest.StreamArchive(t, root, nil), bytes.Repeat([]byte("x"), 256<<10)...)
	if _, err := ociimage.WriteBuildLayout(context.Background(), ocitest.ContainerBuildOf(t, root, archive), filepath.Join(t.TempDir(), "oci")); err != nil {
		t.Fatal(err)
	}
}

// Ending the context stops the stream and its descendants. A descendant that holds the stream's
// stdout open therefore does not keep the build waiting.
func TestWriteBuildLayoutStopsTheStreamsDescendants(t *testing.T) {
	t.Parallel()
	b := ocitest.ContainerBuild(t, strings.Repeat("ab", 32))
	dir := filepath.Dir(b.Dir)
	self, err := os.Readlink(ocitest.Stream(b))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(self, filepath.Join(dir, "stream-child")); err != nil {
		t.Fatal(err)
	}
	// The child blocks reading hold, and the stream blocks reading its archive. Both are FIFOs.
	for _, name := range []string{"archive.tar", "hold"} {
		path := filepath.Join(dir, name)
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
		if err := syscall.Mkfifo(path, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := ociimage.WriteBuildLayout(ctx, b, filepath.Join(t.TempDir(), "oci"))
		done <- err
	}()
	// Opening a FIFO for writing returns once its reader has opened it. After both, the child is
	// running and the stream has started it.
	for _, name := range []string{"hold", "archive.tar"} {
		w, err := os.OpenFile(filepath.Join(dir, name), os.O_WRONLY, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer w.Close()
	}
	cancel()
	if err := <-done; err == nil {
		t.Error("a cancelled build succeeded")
	}
}

// Compare the decoded contract with the original sources, even when the image directory lost a link
// or linked a different file.
func TestDeclaredContractFiles(t *testing.T) {
	for format, b := range builds(t) {
		t.Run(format.Name(), func(t *testing.T) {
			src := t.TempDir()
			write := func(dir, name, content string) string {
				t.Helper()
				path := filepath.Join(dir, name)
				if err := os.WriteFile(path, []byte(content), 0644); err != nil {
					t.Fatal(err)
				}
				return path
			}
			declared := map[string]string{}
			for _, name := range []string{"flavor-facts.json", "hooks.json", "orchestration.json", "secrets.json"} {
				content := `{"file":"` + name + `"}`
				declared[name] = write(src, name, content)
				write(b.Dir, name, content)
			}
			write(b.Dir, "unrelated.json", "{}")
			build := func() *ociimage.Manifests {
				t.Helper()
				out := filepath.Join(t.TempDir(), "layout")
				if _, err := ociimage.WriteBuildLayout(t.Context(), b, out); err != nil {
					t.Fatal(err)
				}
				return ocitest.ReadLayout(t, out)
			}
			original := build()
			b.ContractFiles = declared
			checked := build()
			if checked.ContractDigest != original.ContractDigest {
				t.Error("checking declarations changed the contract digest")
			}
			if _, ok := checked.Contract.Files()["unrelated.json"]; ok {
				t.Error("included an unrelated file")
			}

			declared["new-part.json"] = write(b.Dir, "new-part.json", "{}")
			refused(t, b, `chalkos.imageDirectory.contractFiles."new-part.json" is missing`)
			delete(declared, "new-part.json")
			write(src, "hooks.json", `{"file":"other.json"}`)
			refused(t, b, `chalkos.imageDirectory.contractFiles."hooks.json" differs`)
			write(src, "hooks.json", `{"file":"hooks.json"} `)
			refused(t, b, `chalkos.imageDirectory.contractFiles."hooks.json" differs`)
			if err := os.Remove(filepath.Join(b.Dir, "hooks.json")); err != nil {
				t.Fatal(err)
			}
			refused(t, b, `chalkos.imageDirectory.contractFiles."hooks.json" is missing`)
		})
	}
}

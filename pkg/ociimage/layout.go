package ociimage

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"hash"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/layout"

	"github.com/chalkos-dev/chalkos/pkg/atomicfile"
)

// IsLayout reports whether dir is an OCI image layout, that is, contains an oci-layout file.
func IsLayout(dir string) bool {
	_, err := os.Stat(filepath.Join(dir, "oci-layout"))
	return err == nil
}

// WriteLayout writes a chalkos image as an OCI image layout into the new directory out. It contains
// every manifest of the image's format, the root first, each listed in index.json with its artifact
// type. WriteLayout returns the root manifest's digest. out is written as in atomicfile.NewDir. If
// ctx ends, copying a layer stops.
func WriteLayout(ctx context.Context, ms *Manifests, out string) (v1.Hash, error) {
	var digest v1.Hash
	err := atomicfile.NewDir(out, func(tmp string) (err error) {
		digest, err = FillLayout(ctx, ms, tmp)
		return err
	})
	return digest, err
}

// FillLayout writes the same layout as WriteLayout, but directly into the empty directory tmp. It
// is for callers that use atomicfile.NewDir themselves, to check the layout before it is renamed.
func FillLayout(ctx context.Context, ms *Manifests, tmp string) (v1.Hash, error) {
	if _, err := layout.Write(tmp, empty.Index); err != nil {
		return v1.Hash{}, err
	}
	if _, err := AppendLayout(ctx, ms, tmp, nil); err != nil {
		return v1.Hash{}, err
	}
	root, err := ms.Root.Digest()
	if err != nil {
		return v1.Hash{}, err
	}
	return root, finishLayout(tmp)
}

// AppendLayout adds the chalkos image ms to the OCI image layout dir. It first writes the missing
// blobs of every manifest. It then adds the missing index.json entries like AddIndexEntries, in the
// order of Descriptors. The root's entry has rootAnnotations. Each referrer's has its artifact type
// and no annotations.
//
// It reports whether it added anything. It adds nothing if index.json already lists the root with
// rootAnnotations and every referrer with its artifact type, and the layout has all their
// manifests, configs and layers.
//
// A layout of a single image, as from WriteLayout, only lists the root and then its referrers in
// index.json. ReadLayout reads such a layout and refuses any other. A layout of many images, such
// as the directory chalkbuild copy writes, lists each image's entries in the same order among those
// of other images. LayoutStore reads it, and finds an image's referrers by artifact type and
// subject wherever their entries are.
func AppendLayout(ctx context.Context, ms *Manifests, dir string, rootAnnotations map[string]string) (bool, error) {
	descs, err := ms.Descriptors()
	if err != nil {
		return false, err
	}
	descs[0].Annotations = rootAnnotations
	im, err := readIndex(dir)
	if err != nil {
		return false, err
	}
	held := !merge(im, descs)
	for _, img := range ms.All() {
		if !held {
			break
		}
		if held, err = HasImageBlobs(dir, img); err != nil {
			return false, err
		}
	}
	if held {
		return false, nil
	}
	for _, img := range ms.All() {
		if err := WriteImage(ctx, dir, img); err != nil {
			return false, err
		}
	}
	return true, AddIndexEntries(dir, descs...)
}

// AddIndexEntries adds the missing entries to the index.json of the OCI image layout dir. An
// existing entry matches if it has the same digest and all annotations of the new one. If a
// matching entry has a different artifact type or none, it gets the new one's. All other entries
// are appended.
//
// It holds an exclusive flock on dir while it reads and replaces index.json, so two concurrent
// writers both keep their entries. index.json is replaced by renaming a temporary file, with mode
// 0644. Write the blobs that the entries refer to first; that does not need the lock.
func AddIndexEntries(dir string, entries ...v1.Descriptor) error {
	f, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer f.Close()
	if err := atomicfile.Flock(f, true); err != nil {
		return fmt.Errorf("lock %s: %w", dir, err)
	}
	im, err := readIndex(dir)
	if err != nil {
		return err
	}
	if !merge(im, entries) {
		return nil
	}
	data, err := json.Marshal(im)
	if err != nil {
		return err
	}
	return atomicfile.Replace(filepath.Join(dir, "index.json"), data, 0o644)
}

// readIndex reads the index.json of the OCI image layout dir.
func readIndex(dir string) (*v1.IndexManifest, error) {
	f, err := os.Open(filepath.Join(dir, "index.json"))
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return v1.ParseIndexManifest(f)
}

// merge adds entries to im by the rules of AddIndexEntries and reports whether it changed im.
func merge(im *v1.IndexManifest, entries []v1.Descriptor) bool {
	changed := false
	for _, d := range entries {
		i := slices.IndexFunc(im.Manifests, func(e v1.Descriptor) bool { return names(e, d) })
		switch {
		case i < 0:
			im.Manifests = append(im.Manifests, d)
		case d.ArtifactType != "" && im.Manifests[i].ArtifactType != d.ArtifactType:
			im.Manifests[i].ArtifactType = d.ArtifactType
		default:
			continue
		}
		changed = true
	}
	return changed
}

// names reports whether the index entry e refers to the same manifest as d and has every annotation
// of d.
func names(e, d v1.Descriptor) bool {
	if e.Digest != d.Digest {
		return false
	}
	for k, v := range d.Annotations {
		if e.Annotations[k] != v {
			return false
		}
	}
	return true
}

// HasBlob reports whether the OCI image layout dir has the blob with the given digest.
func HasBlob(dir string, d v1.Hash) bool {
	_, err := os.Stat(filepath.Join(dir, "blobs", d.Algorithm, d.Hex))
	return err == nil
}

// HasImageBlobs reports whether the OCI image layout dir has img's manifest, its config and every
// layer that WriteImage writes. It does not check their content.
func HasImageBlobs(dir string, img v1.Image) (bool, error) {
	d, err := img.Digest()
	if err != nil {
		return false, err
	}
	m, err := img.Manifest()
	if err != nil {
		return false, err
	}
	if !HasBlob(dir, d) || !HasBlob(dir, m.Config.Digest) {
		return false, nil
	}
	for _, l := range m.Layers {
		if l.MediaType.IsDistributable() && !HasBlob(dir, l.Digest) {
			return false, nil
		}
	}
	return true, nil
}

// WriteImage writes img's layers, config and manifest into the OCI image layout dir, using
// WriteBlob. Like a push, it leaves out layers that a registry need not have, such as the foreign
// layers of Windows images. It therefore never fetches a layer from the URLs in its descriptor.
func WriteImage(ctx context.Context, dir string, img v1.Image) error {
	m, err := img.Manifest()
	if err != nil {
		return err
	}
	for _, d := range m.Layers {
		if !d.MediaType.IsDistributable() {
			continue
		}
		l, err := img.LayerByDigest(d.Digest)
		if err != nil {
			return err
		}
		if err := WriteBlob(ctx, dir, d, l.Compressed); err != nil {
			return fmt.Errorf("the layer %s: %w", d.Digest, err)
		}
	}
	config, err := img.RawConfigFile()
	if err != nil {
		return err
	}
	if err := WriteBlob(ctx, dir, m.Config, BytesOpener(config)); err != nil {
		return fmt.Errorf("the config %s: %w", m.Config.Digest, err)
	}
	desc, err := descriptorOf(img)
	if err != nil {
		return err
	}
	manifest, err := img.RawManifest()
	if err != nil {
		return err
	}
	return WriteBlob(ctx, dir, desc, BytesOpener(manifest))
}

// BytesOpener returns a function that opens b, for use with WriteBlob.
func BytesOpener(b []byte) func() (io.ReadCloser, error) {
	return func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(b)), nil }
}

// WriteBlob writes the blob desc, whose content comes from open, into the OCI image layout dir. It
// does nothing if the layout already has the blob. The content goes to a temporary file, which is
// renamed only after its bytes match desc's digest and size. The layout therefore never contains a
// blob that does not match its name, and an existing blob needs no new check. If ctx ends, the copy
// stops.
func WriteBlob(ctx context.Context, dir string, desc v1.Descriptor, open func() (io.ReadCloser, error)) error {
	d := desc.Digest
	if d.Algorithm != "sha256" {
		return fmt.Errorf("blob %s: a layout's blobs are checked by sha256 digests alone", d)
	}
	if HasBlob(dir, d) {
		return nil
	}
	path := filepath.Join(dir, "blobs", d.Algorithm, d.Hex)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	rc, err := open()
	if err != nil {
		return err
	}
	defer rc.Close()
	tmp, err := os.CreateTemp(filepath.Dir(path), ".tmp-"+d.Hex)
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(tmp, h), ctxReader{ctx, rc})
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return fmt.Errorf("blob %s: %w", d, err)
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != d.Hex || n != desc.Size {
		return fmt.Errorf("blob %s: read %d bytes of the digest sha256:%s, not the %d bytes its descriptor names", d, n, got, desc.Size)
	}
	if err := os.Chmod(tmp.Name(), 0o644); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// finishLayout restricts the file modes of a layout in tmp before the layout becomes visible.
// layout.Write and AppendDescriptor write index.json and oci-layout world-writable, but a finished
// layout is read-only.
func finishLayout(tmp string) error {
	for _, name := range []string{"oci-layout", "index.json"} {
		if err := os.Chmod(filepath.Join(tmp, name), 0o644); err != nil {
			return err
		}
	}
	return os.Chmod(tmp, 0o755)
}

// ctxReader fails once ctx ends, so that Ctrl-C can stop the copy of a store of several gigabytes.
type ctxReader struct {
	ctx context.Context
	io.ReadCloser
}

func (r ctxReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.ReadCloser.Read(p)
}

// VerifiedReader reads a layer's content and hashes every byte. Verify then checks that exactly the
// bytes for the layer's Digest and Size were read. Local layers need this as much as remote ones,
// because a layout's blob store does not check a blob against the digest in its file name.
// WriteBlob and io.Copy ignore the error of Close. Therefore call Verify after both the copy and
// closing its destination succeeded.
type VerifiedReader struct {
	io.ReadCloser
	hash hash.Hash
	n    int64
	want v1.Hash
	size int64
}

// NewVerifiedReader returns a VerifiedReader for the content of layer l.
func NewVerifiedReader(l v1.Layer) (*VerifiedReader, error) {
	want, err := l.Digest()
	if err != nil {
		return nil, err
	}
	size, err := l.Size()
	if err != nil {
		return nil, err
	}
	rc, err := l.Compressed()
	if err != nil {
		return nil, err
	}
	return &VerifiedReader{ReadCloser: rc, hash: sha256.New(), want: want, size: size}, nil
}

func (v *VerifiedReader) Read(p []byte) (int, error) {
	n, err := v.ReadCloser.Read(p)
	v.hash.Write(p[:n])
	v.n += int64(n)
	return n, err
}

// Verify fails unless exactly the bytes for the layer's Digest and Size were read.
func (v *VerifiedReader) Verify() error {
	if v.n != v.size {
		return fmt.Errorf("read %d bytes, not the %d its descriptor names", v.n, v.size)
	}
	got := v1.Hash{Algorithm: v.want.Algorithm, Hex: hex.EncodeToString(v.hash.Sum(nil))}
	if got != v.want {
		return fmt.Errorf("read a blob of digest %s, not %s", got, v.want)
	}
	return nil
}

// ReadLayout reads the chalkos image from an OCI image layout as written by WriteLayout. index.json
// must list only the image's root manifest and then its referrers in the format's order. ReadLayout
// checks each manifest and config against its digest. Use VerifiedReader to check the layers.
func ReadLayout(ctx context.Context, dir string) (*Manifests, error) {
	p, err := layout.FromPath(dir)
	if err != nil {
		return nil, err
	}
	index, err := p.ImageIndex()
	if err != nil {
		return nil, err
	}
	im, err := index.IndexManifest()
	if err != nil {
		return nil, err
	}
	if len(im.Manifests) == 0 {
		return nil, fmt.Errorf("%s names no manifest in its index.json", dir)
	}
	s := LayoutStore(index)
	root, err := s.Image(ctx, im.Manifests[0].Digest)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", dir, err)
	}
	ms, err := Resolve(ctx, s, root)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", dir, err)
	}
	want, err := ms.Descriptors()
	if err != nil {
		return nil, err
	}
	if !slices.EqualFunc(im.Manifests, want, func(a, b v1.Descriptor) bool { return a.Digest == b.Digest }) {
		return nil, fmt.Errorf("%s names %d manifests in its index.json, %s; an image of the %s format names %d, %s, in that order", dir, len(im.Manifests), digests(im.Manifests), ms.Format.Name(), len(want), digests(want))
	}
	return ms, nil
}

// digests lists the digests of descs for an error.
func digests(descs []v1.Descriptor) string {
	var s []string
	for _, d := range descs {
		s = append(s, d.Digest.String())
	}
	return strings.Join(s, ", ")
}

// checkBlobDigest fails unless data has exactly size bytes and the digest want.
func checkBlobDigest(data []byte, want v1.Hash, size int64) error {
	got, n, err := v1.SHA256(bytes.NewReader(data))
	if err != nil {
		return err
	}
	if n != size {
		return fmt.Errorf("is %d bytes, not the %d its descriptor names", n, size)
	}
	if got != want {
		return fmt.Errorf("hashes to %s, not %s", got, want)
	}
	return nil
}

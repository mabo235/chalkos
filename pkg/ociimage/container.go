package ociimage

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/layout"
	"github.com/google/go-containerregistry/pkg/v1/types"

	"github.com/chalkos-dev/chalkos/pkg/arch"
	"github.com/chalkos-dev/chalkos/pkg/constants"
	"github.com/chalkos-dev/chalkos/pkg/schema"
)

// ContainerFormat stores a container image, which Docker runs, for the container platform. It
// consists of two manifests:
//
//   - A runnable image manifest. Its annotations are the format, container, the digest of the
//     image's contract layer, and the image's name and root hash.
//   - The contract, as an OCI referrer with the artifact type
//     application/vnd.chalkos.image.contract.v1 and the runnable manifest as its subject.
var ContainerFormat Format = containerFormat{}

// ErrNoReferrer means that a runnable image lacks the contract referrer its manifest pins. Read
// skips a mirror without the referrer and tries the next source.
var ErrNoReferrer = errors.New("no chalkos referrer")

type containerFormat struct{}

func (containerFormat) Name() string { return "container" }

func (f containerFormat) Describe() string {
	return "a runnable image manifest annotated " + FormatAnnotation + "=" + f.Name() + ", whose contract is an OCI referrer of the artifact type " + ContractArtifactType + " that the manifest pins by its " + ContractAnnotation + " annotation"
}

// Platforms returns only the container platform.
func (containerFormat) Platforms() []string { return []string{constants.ContainerPlatform} }

func (f containerFormat) Owns(m *v1.Manifest) bool {
	return m.ArtifactType == "" && m.Config.MediaType.IsConfig() && m.Annotations[FormatAnnotation] == f.Name()
}

// Resolve finds the contract referrer that root pins. This is the first referrer whose only
// contract layer has the digest in root's contract annotation, and that describes the image with
// the root hash and name in root's annotations.
//
// Every other referrer is ignored. Someone who can push to the repository, or who serves it as a
// mirror, can therefore add referrers, but cannot change which contract a reader accepts for the
// runnable manifest's digest. A referrer with the pinned layer that describes another image only
// fails the read if no other referrer describes the right one.
func (containerFormat) Resolve(ctx context.Context, s Store, root v1.Image) (*Manifests, error) {
	m, err := root.Manifest()
	if err != nil {
		return nil, err
	}
	rootHash := m.Annotations[RootHashAnnotation]
	if !schema.IsRootHash(rootHash) {
		return nil, fmt.Errorf("its manifest's %s is %q, not 64 lower-case hex digits", RootHashAnnotation, rootHash)
	}
	pinned, err := v1.NewHash(m.Annotations[ContractAnnotation])
	if err != nil {
		return nil, fmt.Errorf("its manifest's %s is %q, which pins no contract layer: %w", ContractAnnotation, m.Annotations[ContractAnnotation], err)
	}
	subject, err := root.Digest()
	if err != nil {
		return nil, err
	}
	descs, err := s.Referrers(ctx, subject, ContractArtifactType)
	if err != nil {
		return nil, fmt.Errorf("its referrers: %w", err)
	}
	seen := map[v1.Hash]bool{}
	var unread []string
	var invalid []error
	for _, d := range descs {
		if seen[d.Digest] {
			continue
		}
		seen[d.Digest] = true
		img, err := s.Image(ctx, d.Digest)
		if err != nil {
			unread = append(unread, fmt.Sprintf("%s: %v", d.Digest, err))
			continue
		}
		if !pins(img, subject, pinned) {
			continue
		}
		ms, err := containerManifests(root, img, pinned, rootHash, m.Annotations[NameAnnotation])
		if err != nil {
			invalid = append(invalid, fmt.Errorf("its contract referrer %s: %w", d.Digest, err))
			continue
		}
		return ms, nil
	}
	// A referrer has the pinned layer but does not describe the image, and no other one does
	// either. Report what is wrong with it, because the contract does exist.
	if len(invalid) > 0 {
		return nil, errors.Join(invalid...)
	}
	err = fmt.Errorf("%w: no referrer of the artifact type %s holds the contract layer %s its manifest pins", ErrNoReferrer, ContractArtifactType, pinned)
	if len(unread) > 0 {
		err = fmt.Errorf("%w; %d referrers could not be read: %s", err, len(unread), strings.Join(unread, "; "))
	}
	return nil, err
}

// pins reports whether img is a contract artifact that refers to subject and whose contract layer
// has the digest pinned.
func pins(img v1.Image, subject, pinned v1.Hash) bool {
	m, err := img.Manifest()
	if err != nil || m.ArtifactType != ContractArtifactType || m.Subject == nil || m.Subject.Digest != subject {
		return false
	}
	d, err := find(m, ContractType)
	return err == nil && d.Digest == pinned
}

// containerManifests combines root and its contract artifact img, which has the contract layer
// pinned, into a container image. The contract must describe the image with the root hash and name
// in root's annotations.
func containerManifests(root, img v1.Image, pinned v1.Hash, rootHash, name string) (*Manifests, error) {
	h, err := ReadContractHeader(img)
	if err != nil {
		return nil, err
	}
	if h.RootHash != rootHash {
		return nil, fmt.Errorf("its header names the root hash %s, but the runnable manifest's %s names %s", h.RootHash, RootHashAnnotation, rootHash)
	}
	c, md, err := contractOf(img, h)
	if err != nil {
		return nil, err
	}
	if md.Name != name {
		return nil, fmt.Errorf("its metadata.json names the image %q, but the runnable manifest's %s names %q", md.Name, NameAnnotation, name)
	}
	return &Manifests{Format: ContainerFormat, Root: root, Referrers: []v1.Image{img}, Header: h, Contract: c, Metadata: md, ContractManifest: img, ContractDigest: pinned}, nil
}

// SecureBoot returns false. A container runs on its host's kernel and does not boot.
func (containerFormat) SecureBoot() bool { return false }

// BuildInputs returns the stream, which is the program that writes the runnable image.
func (containerFormat) BuildInputs() []BuildInput { return []BuildInput{StreamInput} }

// maxStreamJSON limits the size of the config and manifest.json from a stream. Real ones are a few
// KiB.
const maxStreamJSON = 1 << 20

// WriteBuild writes the layout of a container build. The same build and the same chalkbuild always
// write the same layout. It has three parts:
//
//   - the contract from b.Dir, whose digest the runnable manifest pins;
//   - the runnable image, which the program b.Stream writes as a docker archive. Its layers are
//     gzipped, and its config is labelled with the image's name and root hash.
//   - the contract artifact, which refers to the runnable manifest.
func (f containerFormat) WriteBuild(ctx context.Context, b Build, tmp string) error {
	c, err := ReadContractDir(b.Dir)
	if err != nil {
		return err
	}
	md, err := schema.ParseMetadata(c.Metadata)
	if err != nil {
		return err
	}
	// The runnable manifest pins the digest of the contract layer. The layer does not depend on the
	// runnable image, so its digest can be computed first.
	data, err := c.Tar()
	if err != nil {
		return err
	}
	contract := BytesBlob(ContractType, data)
	p, err := layout.Write(tmp, empty.Index)
	if err != nil {
		return err
	}
	runnable, cf, err := writeRunnable(ctx, p, tmp, b.Inputs[StreamInput])
	if err != nil {
		return err
	}
	// Check that the stream is the image in the directory. The platform's build labels its config
	// with the name and root hash from metadata.json.
	for _, l := range []struct{ key, want string }{{NameAnnotation, md.Name}, {RootHashAnnotation, md.RootHash}} {
		if got := cf.Config.Labels[l.key]; got != l.want {
			return fmt.Errorf("the runnable image's config labels it %s %q, but metadata.json names %q", l.key, got, l.want)
		}
	}
	annotations := maps.Clone(md.Annotations)
	if annotations == nil {
		annotations = map[string]string{}
	}
	annotations[NameAnnotation], annotations[RootHashAnnotation] = md.Name, md.RootHash
	// The contract artifact keeps the image's name and root hash annotations, which the fallback
	// index shows. The format and contract annotations belong only to the runnable manifest.
	contractAnnotations := maps.Clone(annotations)
	annotations[FormatAnnotation] = f.Name()
	annotations[ContractAnnotation] = contract.Digest.String()
	runnable.Annotations = annotations
	raw, err := json.Marshal(runnable)
	if err != nil {
		return err
	}
	subject, err := writeLayoutBlob(p, types.OCIManifestSchema1, raw)
	if err != nil {
		return err
	}
	if err := p.AppendDescriptor(subject); err != nil {
		return err
	}
	a, ok := arch.ByGOARCH(cf.Architecture)
	if !ok {
		return fmt.Errorf("the runnable image's config names the architecture %q, for which chalkos builds no images", cf.Architecture)
	}
	h := Header{ImageID: md.ID, RootHash: md.RootHash, Architecture: a.Name, Platform: md.Platform, Revision: md.Revision, Tag: md.Tag}
	img, err := BuildContract(h, contractAnnotations, contract, subject)
	if err != nil {
		return err
	}
	desc, err := descriptorOf(img)
	if err != nil {
		return err
	}
	// The contract layer is the only layer that the contract artifact adds to the layout.
	if err := WriteImage(ctx, tmp, img); err != nil {
		return err
	}
	if err := p.AppendDescriptor(desc); err != nil {
		return err
	}
	return finishLayout(tmp)
}

// writeRunnable runs the program stream, which writes a docker archive like streamLayeredImage
// does, and writes the archive's image into the layout p at tmp. It gzips each layer as it reads
// it. It keeps the config as it is in the archive, after checking its diff IDs against the layers.
// It returns the image's manifest, without annotations and not yet written, and its config.
func writeRunnable(ctx context.Context, p layout.Path, tmp, stream string) (v1.Manifest, *v1.ConfigFile, error) {
	cmd := exec.CommandContext(ctx, stream)
	// Run the stream in its own process group, so that all of it can be killed when ctx ends or the
	// archive is broken. Otherwise a descendant that holds its stdout or stderr open would block
	// the reads and Wait. WaitDelay limits how long Wait then waits for the pipes.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	killGroup := func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.Cancel = killGroup
	cmd.WaitDelay = streamWaitDelay
	stderr := &tail{max: maxStreamStderr}
	cmd.Stderr = stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return v1.Manifest{}, nil, err
	}
	if err := cmd.Start(); err != nil {
		return v1.Manifest{}, nil, err
	}
	layers, diffIDs, files, err := readArchive(stdout, filepath.Join(tmp, "blobs", "sha256"))
	if err != nil {
		// The archive is broken, so the rest of the program's output is useless.
		_ = killGroup()
		_ = cmd.Wait()
		return v1.Manifest{}, nil, err
	}
	// The archive ends before the stream does: a tar writer adds padding, and the program may write
	// more. Read all of it, because the program would otherwise block on a full pipe and Wait would
	// not return.
	if _, err := io.Copy(io.Discard, stdout); err != nil {
		_ = killGroup()
		_ = cmd.Wait()
		return v1.Manifest{}, nil, fmt.Errorf("the stream: %w", err)
	}
	if err := cmd.Wait(); err != nil {
		if msg := strings.TrimSpace(string(stderr.b)); msg != "" {
			return v1.Manifest{}, nil, fmt.Errorf("%s: %w: %s", stream, err, msg)
		}
		return v1.Manifest{}, nil, fmt.Errorf("%s: %w", stream, err)
	}
	var dm []struct {
		Config string
		Layers []string
	}
	if err := json.Unmarshal(files["manifest.json"], &dm); err != nil {
		return v1.Manifest{}, nil, fmt.Errorf("the stream's manifest.json: %w", err)
	}
	if len(dm) != 1 {
		return v1.Manifest{}, nil, fmt.Errorf("the stream's manifest.json names %d images, not one", len(dm))
	}
	config, ok := files[dm[0].Config]
	if !ok {
		return v1.Manifest{}, nil, fmt.Errorf("the stream holds no config %s", dm[0].Config)
	}
	cf, err := v1.ParseConfigFile(bytes.NewReader(config))
	if err != nil {
		return v1.Manifest{}, nil, fmt.Errorf("the stream's config: %w", err)
	}
	if len(cf.RootFS.DiffIDs) != len(dm[0].Layers) {
		return v1.Manifest{}, nil, fmt.Errorf("the stream's config names %d layers, its manifest.json %d", len(cf.RootFS.DiffIDs), len(dm[0].Layers))
	}
	m := v1.Manifest{SchemaVersion: 2, MediaType: types.OCIManifestSchema1}
	for i, name := range dm[0].Layers {
		l, ok := layers[name]
		if !ok {
			return v1.Manifest{}, nil, fmt.Errorf("the stream holds no layer %s, which its manifest.json names", name)
		}
		if diffIDs[name] != cf.RootFS.DiffIDs[i] {
			return v1.Manifest{}, nil, fmt.Errorf("the stream's config names the diff ID %s for its layer %d, but the archive's layer %s has %s", cf.RootFS.DiffIDs[i], i, name, diffIDs[name])
		}
		m.Layers = append(m.Layers, l)
	}
	if m.Config, err = writeLayoutBlob(p, types.OCIConfigJSON, config); err != nil {
		return v1.Manifest{}, nil, err
	}
	return m, cf, nil
}

// readArchive reads a docker archive from r. It gzips each */layer.tar into a blob in the directory
// blobs as it reads it. It returns, by name, the blobs' descriptors, their diff IDs (the digests of
// the uncompressed tars) and the archive's JSON files.
func readArchive(r io.Reader, blobs string) (map[string]v1.Descriptor, map[string]v1.Hash, map[string][]byte, error) {
	if err := os.MkdirAll(blobs, 0o755); err != nil {
		return nil, nil, nil, err
	}
	layers, diffIDs, files := map[string]v1.Descriptor{}, map[string]v1.Hash{}, map[string][]byte{}
	tr := tar.NewReader(r)
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return layers, diffIDs, files, nil
		}
		if err != nil {
			return nil, nil, nil, fmt.Errorf("the stream: %w", err)
		}
		switch {
		case h.Typeflag != tar.TypeReg:
		case strings.HasSuffix(h.Name, "/layer.tar"):
			if layers[h.Name], diffIDs[h.Name], err = gzipBlob(blobs, tr); err != nil {
				return nil, nil, nil, fmt.Errorf("the stream's %s: %w", h.Name, err)
			}
		case strings.HasSuffix(h.Name, ".json"):
			data, err := io.ReadAll(io.LimitReader(tr, maxStreamJSON+1))
			if err != nil {
				return nil, nil, nil, fmt.Errorf("the stream: %w", err)
			}
			if len(data) > maxStreamJSON {
				return nil, nil, nil, fmt.Errorf("the stream's %s is larger than %d bytes", h.Name, maxStreamJSON)
			}
			files[h.Name] = data
		}
	}
}

// gzipBlob gzips the layer tar from r into a blob in the directory blobs. It returns the blob's
// descriptor and its diff ID, the digest of the tar. Go's gzip writes no name and no time, so the
// same tar and the same Go version always give the same blob.
func gzipBlob(blobs string, r io.Reader) (v1.Descriptor, v1.Hash, error) {
	f, err := os.CreateTemp(blobs, ".layer-")
	if err != nil {
		return v1.Descriptor{}, v1.Hash{}, err
	}
	defer os.Remove(f.Name())
	blob, diff := sha256.New(), sha256.New()
	counted := &counter{w: io.MultiWriter(f, blob)}
	zw := gzip.NewWriter(counted)
	_, err = io.Copy(io.MultiWriter(zw, diff), r)
	if cerr := zw.Close(); err == nil {
		err = cerr
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return v1.Descriptor{}, v1.Hash{}, err
	}
	d := v1.Hash{Algorithm: "sha256", Hex: hex.EncodeToString(blob.Sum(nil))}
	if err := os.Chmod(f.Name(), 0o644); err != nil {
		return v1.Descriptor{}, v1.Hash{}, err
	}
	if err := os.Rename(f.Name(), filepath.Join(blobs, d.Hex)); err != nil {
		return v1.Descriptor{}, v1.Hash{}, err
	}
	return v1.Descriptor{MediaType: types.OCILayer, Size: counted.n, Digest: d},
		v1.Hash{Algorithm: "sha256", Hex: hex.EncodeToString(diff.Sum(nil))}, nil
}

// streamWaitDelay is how long Wait waits for a stream's pipes to close after the stream exited or
// was killed.
const streamWaitDelay = 10 * time.Second

// maxStreamStderr is how many bytes from the end of a stream's standard error are kept for its
// error.
const maxStreamStderr = 4 << 10

// tail keeps the last max bytes written to it.
type tail struct {
	max int
	b   []byte
}

func (t *tail) Write(p []byte) (int, error) {
	t.b = append(t.b, p...)
	if len(t.b) > t.max {
		t.b = t.b[len(t.b)-t.max:]
	}
	return len(p), nil
}

// counter counts the bytes written through it.
type counter struct {
	w io.Writer
	n int64
}

func (c *counter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	c.n += int64(n)
	return n, err
}

// writeLayoutBlob writes data as a blob in the layout p and returns its descriptor.
func writeLayoutBlob(p layout.Path, mediaType types.MediaType, data []byte) (v1.Descriptor, error) {
	d, size, err := v1.SHA256(bytes.NewReader(data))
	if err != nil {
		return v1.Descriptor{}, err
	}
	return v1.Descriptor{MediaType: mediaType, Size: size, Digest: d}, p.WriteBlob(d, io.NopCloser(bytes.NewReader(data)))
}

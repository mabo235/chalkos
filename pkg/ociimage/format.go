package ociimage

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	v1 "github.com/google/go-containerregistry/pkg/v1"

	"github.com/chalkos-dev/chalkos/pkg/atomicfile"
	"github.com/chalkos-dev/chalkos/pkg/schema"
)

// Format is a way of storing a chalkos image as OCI manifests. It defines which manifest a
// reference points to, which manifests refer to that one, how they are bound together, and for
// which platforms it is used.
//
// The functions of this package that read and write images find the format through FormatOf,
// FormatOfPlatform, Resolve and NewManifests. Formats lists the supported ones. To add a format,
// implement Format, add it to Formats, and add its rows to ocitest.FormatImages and imagepull's
// formats. Their tests fail until the rows exist.
type Format interface {
	// Name returns the format's name for messages: disk or container.
	Name() string
	// Describe says what an image in this format is, for errors that list the formats.
	Describe() string
	// Platforms returns the platforms whose images use this format. No two formats may return the
	// same platform. The default format returns none, because it is used for every platform that no
	// format names; see FormatOfPlatform.
	Platforms() []string
	// Owns reports whether m is the root manifest of an image in this format. The root manifest is
	// the one that references and tags point to. Only one format may own a manifest.
	Owns(m *v1.Manifest) bool
	// Resolve reads the image with the root manifest root from s. It returns the manifests that
	// refer to root, after checking how they are bound to it, and the image's header and contract.
	// The package function Resolve calls it and checks the header's platform against the format.
	Resolve(ctx context.Context, s Store, root v1.Image) (*Manifests, error)
	// SecureBoot reports whether images in this format boot a UKI and a boot loader that Secure
	// Boot checks. chalkbuild sign signs these.
	SecureBoot() bool
	// BuildInputs returns the inputs a build needs besides its image directory. WriteBuildLayout
	// refuses a build if one of them is missing or if it has any other input.
	BuildInputs() []BuildInput
	// WriteBuild writes the OCI layout of an image's build into the empty directory tmp, as an
	// image's oci attribute does. The function WriteBuildLayout checks the build's inputs, calls
	// WriteBuild and reads the layout back.
	WriteBuild(ctx context.Context, b Build, tmp string) error
}

// Formats lists the supported formats in the order used in errors.
var Formats = []Format{DiskFormat, ContainerFormat}

// Manifests is a chalkos image as stored by its format. It has the root manifest, the manifests
// that refer to it, and the image's header and contract. References and tags point to the root
// manifest.
type Manifests struct {
	Format Format
	// Root is the manifest that a reference points to.
	Root v1.Image
	// Referrers have Root as their subject, in the order they are written after it. The disk format
	// has none.
	Referrers []v1.Image
	Header    Header
	Contract  Contract
	Metadata  schema.Metadata
	// ContractManifest is the manifest with the contract layer: Root in the disk format, the
	// contract referrer in the container format.
	ContractManifest v1.Image
	// ContractDigest is the digest of the contract layer. In the container format the root manifest
	// pins it.
	ContractDigest v1.Hash
}

// All returns the image's manifests in the order they are written: Root, then the referrers.
func (ms *Manifests) All() []v1.Image {
	return append([]v1.Image{ms.Root}, ms.Referrers...)
}

// Descriptors returns the descriptors of All as they appear in an OCI layout's index.json, with
// each manifest's media type, digest, size and artifact type.
func (ms *Manifests) Descriptors() ([]v1.Descriptor, error) {
	var out []v1.Descriptor
	for _, img := range ms.All() {
		d, err := descriptorOf(img)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, nil
}

// Referred reports whether a reader that resolves the root in s will find all referrers of the
// image. Each must be listed among the root's referrers and served by its digest, with its config
// and layers. It returns true for an image without referrers.
func (ms *Manifests) Referred(ctx context.Context, s Store) (bool, error) {
	descs, err := ms.Descriptors()
	if err != nil {
		return false, err
	}
	for _, d := range descs[1:] {
		if ok, err := referred(ctx, s, descs[0].Digest, d); err != nil || !ok {
			return false, err
		}
	}
	return true, nil
}

// referred reports whether s lists the manifest d among the referrers of subject and serves it. If
// s is a blobStore, it must also have the config and layers. A listed manifest that s fails to
// serve, such as one deleted since, counts as missing. If there is another cause, the write that
// follows will run into it.
func referred(ctx context.Context, s Store, subject v1.Hash, d v1.Descriptor) (bool, error) {
	listed, err := s.Referrers(ctx, subject, d.ArtifactType)
	if err != nil {
		return false, err
	}
	if !slices.ContainsFunc(listed, func(l v1.Descriptor) bool { return l.Digest == d.Digest }) {
		return false, nil
	}
	img, err := s.Image(ctx, d.Digest)
	if err != nil {
		return false, nil
	}
	if bs, ok := s.(blobStore); ok {
		return bs.hasBlobs(ctx, img)
	}
	return true, nil
}

// blobStore is a Store that can tell whether it has an image's config and layers. A registry's
// Image succeeds even without them.
type blobStore interface {
	hasBlobs(ctx context.Context, img v1.Image) (bool, error)
}

// descriptorOf returns the descriptor of img's manifest, including its artifact type.
func descriptorOf(img v1.Image) (v1.Descriptor, error) {
	raw, err := img.RawManifest()
	if err != nil {
		return v1.Descriptor{}, err
	}
	m, err := img.Manifest()
	if err != nil {
		return v1.Descriptor{}, err
	}
	mt, err := img.MediaType()
	if err != nil {
		return v1.Descriptor{}, err
	}
	d, size, err := v1.SHA256(bytes.NewReader(raw))
	if err != nil {
		return v1.Descriptor{}, err
	}
	return v1.Descriptor{MediaType: mt, Size: size, Digest: d, ArtifactType: m.ArtifactType}, nil
}

// Store is where Resolve finds an image's manifests: a registry as served by a source, an OCI image
// layout, or the images passed to NewManifests.
type Store interface {
	// Image returns the manifest with the given digest, after checking it against the digest.
	Image(ctx context.Context, digest v1.Hash) (v1.Image, error)
	// Referrers returns the descriptors of the manifests with the given artifact type whose subject
	// is the manifest with the given digest.
	Referrers(ctx context.Context, digest v1.Hash, artifactType string) ([]v1.Descriptor, error)
}

// ErrNotChalkos means that a manifest belongs to no chalkos image format: it has no chalkos
// artifact type or config media type, and no format annotation. One example is a KubeVirt
// containerDisk, whose annotations only name the image on its disk. A caller that also handles
// other images, such as a copy of a cluster's images, may treat such a manifest as a plain image.
var ErrNotChalkos = errors.New("it is no chalkos image")

// chalkosMediaTypePrefix is the prefix of the artifact type or config media type of a chalkos
// manifest.
const chalkosMediaTypePrefix = "application/vnd.chalkos."

// FormatOf returns the format whose root manifest m is. It returns ErrNotChalkos for a manifest
// that has nothing to do with chalkos. For a chalkos manifest that is not the root manifest of a
// supported format, it returns an error that names its artifact type. Examples are a container
// image's contract referenced by its own digest, or a newer format. Both errors list the supported
// formats.
func FormatOf(m *v1.Manifest) (Format, error) {
	var owners []Format
	for _, f := range Formats {
		if f.Owns(m) {
			owners = append(owners, f)
		}
	}
	switch {
	case len(owners) == 1:
		return owners[0], nil
	case len(owners) > 1:
		return nil, fmt.Errorf("the %s and %s formats both own its manifest", owners[0].Name(), owners[1].Name())
	case !namesChalkos(m):
		return nil, fmt.Errorf("%w: its manifest names no chalkos artifact type or %s annotation; %s", ErrNotChalkos, FormatAnnotation, supported())
	default:
		return nil, fmt.Errorf("its manifest, of the artifact type %q and the config media type %q, is the image of no supported format; %s", m.ArtifactType, m.Config.MediaType, supported())
	}
}

// namesChalkos reports whether m has a chalkos artifact type, a chalkos config media type or a
// format annotation.
func namesChalkos(m *v1.Manifest) bool {
	_, format := m.Annotations[FormatAnnotation]
	return format || strings.HasPrefix(m.ArtifactType, chalkosMediaTypePrefix) || strings.HasPrefix(string(m.Config.MediaType), chalkosMediaTypePrefix)
}

// supported lists the supported formats for an error.
func supported() string {
	var names []string
	for _, f := range Formats {
		names = append(names, f.Name()+" ("+f.Describe()+")")
	}
	return "the supported formats are " + strings.Join(names, "; ")
}

// defaultFormat is used for every platform that no format in Formats names: metal, kvm and a
// flavor's own platforms. A new format lists its own platforms and does not change this.
var defaultFormat = DiskFormat

// FormatOfPlatform returns the format for the platform's images: the only one in Formats that names
// the platform, or else the default format, the disk format.
func FormatOfPlatform(platform string) (Format, error) {
	if platform == "" {
		return nil, errors.New("the image names no platform")
	}
	var named []Format
	for _, f := range Formats {
		if slices.Contains(f.Platforms(), platform) {
			named = append(named, f)
		}
	}
	switch len(named) {
	case 0:
		return defaultFormat, nil
	case 1:
		return named[0], nil
	default:
		return nil, fmt.Errorf("the %s and %s formats both name the platform %q", named[0].Name(), named[1].Name(), platform)
	}
}

// Resolve reads the chalkos image with the root manifest root from s, using the format from
// FormatOf. It refuses a header whose platform belongs to another format.
func Resolve(ctx context.Context, s Store, root v1.Image) (*Manifests, error) {
	m, err := root.Manifest()
	if err != nil {
		return nil, err
	}
	f, err := FormatOf(m)
	if err != nil {
		return nil, err
	}
	ms, err := f.Resolve(ctx, s, root)
	if err != nil {
		return nil, err
	}
	g, err := FormatOfPlatform(ms.Header.Platform)
	if err != nil {
		return nil, err
	}
	if g != f {
		return nil, fmt.Errorf("it is an image of the %s format, but its header names the platform %s, whose images the %s format stores", f.Name(), ms.Header.Platform, g.Name())
	}
	return ms, nil
}

// NewManifests returns the chalkos image made of root and its referrers. It resolves them through
// root's format, as Resolve does for an image from a registry, and refuses a referrer that the
// format does not bind to root. chalkbuild oci and sign, and tests, use it to check the images they
// build.
func NewManifests(ctx context.Context, root v1.Image, referrers ...v1.Image) (*Manifests, error) {
	s := memoryStore{}
	for _, img := range append([]v1.Image{root}, referrers...) {
		d, err := img.Digest()
		if err != nil {
			return nil, err
		}
		s[d] = img
	}
	ms, err := Resolve(ctx, s, root)
	if err != nil {
		return nil, err
	}
	if len(ms.Referrers) != len(referrers) {
		return nil, fmt.Errorf("the %s format binds %d referrers to the image, not the %d given", ms.Format.Name(), len(ms.Referrers), len(referrers))
	}
	return ms, nil
}

// Build is the output of an image's build, as passed to chalkbuild oci: the image directory, and by
// name the other inputs that its format needs.
type Build struct {
	// Dir is the image directory: metadata.json, schemas/ and the contract files. For the disk
	// format it also contains the raw disk and repart-output.json.
	Dir    string
	Inputs map[BuildInput]string
	// ContractFiles maps declared contract names to their original source paths. WriteBuildLayout
	// checks them against the decoded layer before publication.
	ContractFiles map[string]string
}

// BuildInput is the name of a build input other than the image directory. chalkbuild oci takes it
// as the flag --<name>.
type BuildInput string

// StreamInput is the program that writes the runnable image as a docker archive. The container
// format needs it.
const StreamInput BuildInput = "stream"

// BuildInputs lists all inputs besides the image directory that any of the Formats takes.
var BuildInputs = []BuildInput{StreamInput}

// MissingInputError means that a build lacks an input its format needs.
type MissingInputError struct {
	Format Format
	Input  BuildInput
}

func (e *MissingInputError) Error() string {
	return fmt.Sprintf("the %s format's build needs its %s", e.Format.Name(), e.Input)
}

// checkInputs refuses a build for format f if an input that f needs is missing, or if it has one
// that f does not take.
func checkInputs(f Format, b Build) error {
	for _, in := range BuildInputs {
		takes, given := slices.Contains(f.BuildInputs(), in), b.Inputs[in] != ""
		switch {
		case takes && !given:
			return &MissingInputError{Format: f, Input: in}
		case given && !takes:
			return fmt.Errorf("the %s format's build takes no %s", f.Name(), in)
		}
	}
	return nil
}

// DirectoryFormat returns the format of the image directory dir, based on the platform in its
// metadata.json.
func DirectoryFormat(dir string) (Format, schema.Metadata, error) {
	data, err := os.ReadFile(filepath.Join(dir, "metadata.json"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, schema.Metadata{}, fmt.Errorf("%s holds no metadata.json; it is no image directory, such as a node image's build or a container image's image/", dir)
	}
	if err != nil {
		return nil, schema.Metadata{}, err
	}
	md, err := schema.ParseMetadata(data)
	if err != nil {
		return nil, schema.Metadata{}, fmt.Errorf("%s: %w", dir, err)
	}
	f, err := FormatOfPlatform(md.Platform)
	if err != nil {
		return nil, schema.Metadata{}, fmt.Errorf("%s: %w", dir, err)
	}
	return f, md, nil
}

// WriteBuildLayout writes the OCI layout of b into the new directory out, using the format for the
// platform in b's metadata.json. It reads the layout back with ReadLayout before renaming it into
// place. It returns the descriptors of its manifests, root first. out is written as in
// atomicfile.NewDir.
func WriteBuildLayout(ctx context.Context, b Build, out string) ([]v1.Descriptor, error) {
	f, md, err := DirectoryFormat(b.Dir)
	if err != nil {
		return nil, err
	}
	failed := func(err error) error {
		return fmt.Errorf("%s, of the platform %s, which the %s format stores: %w", b.Dir, md.Platform, f.Name(), err)
	}
	if err := checkInputs(f, b); err != nil {
		return nil, failed(err)
	}
	var descs []v1.Descriptor
	err = atomicfile.NewDir(out, func(tmp string) error {
		if err := f.WriteBuild(ctx, b, tmp); err != nil {
			return failed(err)
		}
		ms, err := ReadLayout(ctx, tmp)
		if err != nil {
			return fmt.Errorf("the layout the %s format wrote: %w", f.Name(), err)
		}
		if ms.Format != f {
			return fmt.Errorf("the %s format wrote a layout of the %s format", f.Name(), ms.Format.Name())
		}
		if err := ms.Contract.checkDeclared(b.ContractFiles); err != nil {
			return failed(err)
		}
		descs, err = ms.Descriptors()
		return err
	})
	return descs, err
}

// memoryStore is a Store of images in memory, by digest.
type memoryStore map[v1.Hash]v1.Image

func (s memoryStore) Image(_ context.Context, d v1.Hash) (v1.Image, error) {
	img, ok := s[d]
	if !ok {
		return nil, fmt.Errorf("no manifest %s was given", d)
	}
	return img, nil
}

func (s memoryStore) Referrers(_ context.Context, d v1.Hash, artifactType string) ([]v1.Descriptor, error) {
	var out []v1.Descriptor
	for _, img := range s {
		m, err := img.Manifest()
		if err != nil {
			return nil, err
		}
		if m.ArtifactType != artifactType || m.Subject == nil || m.Subject.Digest != d {
			continue
		}
		desc, err := descriptorOf(img)
		if err != nil {
			return nil, err
		}
		out = append(out, desc)
	}
	slices.SortFunc(out, func(a, b v1.Descriptor) int { return strings.Compare(a.Digest.String(), b.Digest.String()) })
	return out, nil
}

// formatName returns f's name, or none if f is nil.
func formatName(f Format) string {
	if f == nil {
		return "no"
	}
	return f.Name()
}

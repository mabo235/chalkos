package ociimage

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/remote/transport"
	"github.com/google/go-containerregistry/pkg/v1/types"

	"github.com/chalkos-dev/chalkos/pkg/arch"
	"github.com/chalkos-dev/chalkos/pkg/schema"
)

// ParseReference parses a reference to an image in a registry. It must contain the registry and a
// tag or a digest, such as ghcr.io/example/node-metal:v1.
func ParseReference(ref string) (name.Reference, error) {
	r, err := name.ParseReference(ref, name.StrictValidation)
	if err != nil {
		return nil, fmt.Errorf("%q is no image reference with a registry and a tag or digest: %w", ref, err)
	}
	return r, nil
}

// KeychainSource returns the registry in ref as a source, with the credentials from the default
// keychain. It is contacted over HTTPS. If that fails, plain HTTP is used where
// go-containerregistry allows it: at localhost:<port>, *.localhost, 127.0.0.1, ::1 and RFC 1918
// addresses, each with an optional port.
func KeychainSource(ref string) (Source, error) {
	r, err := ParseReference(ref)
	if err != nil {
		return Source{}, err
	}
	auth, err := authn.DefaultKeychain.Resolve(r.Context())
	if err != nil {
		return Source{}, fmt.Errorf("the credentials of %s: %w", r.Context().RegistryStr(), err)
	}
	return Source{Auth: auth, Insecure: r.Context().Scheme() == "http"}, nil
}

// Push pushes the image's manifests to ref through src, which must not have an endpoint. It pushes
// each by digest, the root first, and then sets the tag in ref, if there is one. A tag therefore
// never points to an image whose referrers are missing from the registry. On a registry without the
// referrers API, the sha256-<digest> fallback tag indexes each referrer. Push returns the reference
// to the root by digest, repository@sha256:….
func Push(ctx context.Context, ms *Manifests, ref string, src Source) (string, error) {
	r, err := ParseReference(ref)
	if err != nil {
		return "", err
	}
	if src.Endpoint != "" {
		return "", fmt.Errorf("push %s: a push goes to the registry the reference names, not to the mirror %s", ref, src.Endpoint)
	}
	s, err := newSource(r, src)
	if err != nil {
		return "", err
	}
	descs, err := ms.Descriptors()
	if err != nil {
		return "", err
	}
	root := descs[0].Digest
	if d, ok := r.(name.Digest); ok && d.DigestStr() != root.String() {
		return "", fmt.Errorf("push %s: the image's root manifest is %s", ref, root)
	}
	p, err := remote.NewPusher(s.opts...)
	if err != nil {
		return "", err
	}
	repo := s.ref.Context()
	for i, img := range ms.All() {
		if err := p.Push(ctx, repo.Digest(descs[i].Digest.String()), img); err != nil {
			return "", fmt.Errorf("push %s: the manifest %s: %w", ref, descs[i].Digest, err)
		}
	}
	for i, img := range ms.Referrers {
		if err := ensureReferred(ctx, p, repo, s.opts, root, img, descs[i+1]); err != nil {
			return "", fmt.Errorf("push %s: the referrer %s: %w", ref, descs[i+1].Digest, err)
		}
	}
	if t, ok := s.ref.(name.Tag); ok {
		if err := p.Push(ctx, t, ms.Root); err != nil {
			return "", fmt.Errorf("push %s: the tag: %w", ref, err)
		}
	}
	return r.Context().Digest(root.String()).String(), nil
}

// ensureReferred makes sure that the registry lists img, with the descriptor desc, among the
// referrers of the manifest subject.
//
// On a registry without the referrers API, go-containerregistry adds a referrer to the
// sha256-<digest> fallback index only when it uploads the referrer's manifest. If the index update
// failed in an earlier push, a retry finds the manifest there and uploads nothing. Push would then
// tag an image whose contract no reader can find. In that case ensureReferred adds the descriptor
// to the index.
func ensureReferred(ctx context.Context, p *remote.Pusher, repo name.Repository, opts []remote.Option, subject v1.Hash, img v1.Image, desc v1.Descriptor) error {
	if ok, err := referred(ctx, RemoteStore(repo, opts), subject, desc); err != nil || ok {
		return err
	}
	m, err := img.Manifest()
	if err != nil {
		return err
	}
	tag := repo.Tag(strings.Replace(subject.String(), ":", "-", 1))
	idx := v1.IndexManifest{SchemaVersion: 2, MediaType: types.OCIImageIndex}
	got, err := remote.Get(tag, append(opts, remote.WithContext(ctx))...)
	if te, ok := errors.AsType[*transport.Error](err); ok && te.StatusCode == http.StatusNotFound {
		err = nil
	} else if err == nil {
		err = json.Unmarshal(got.Manifest, &idx)
	}
	if err != nil {
		return fmt.Errorf("its fallback index %s: %w", tag.TagStr(), err)
	}
	entry := desc
	entry.Annotations = m.Annotations
	idx.Manifests = append(slices.DeleteFunc(idx.Manifests, func(d v1.Descriptor) bool { return d.Digest == desc.Digest }), entry)
	raw, err := json.Marshal(idx)
	if err != nil {
		return err
	}
	return p.Put(ctx, tag, rawIndex(raw))
}

// rawIndex is an index manifest in the form Pusher.Put accepts.
type rawIndex []byte

func (r rawIndex) RawManifest() ([]byte, error)        { return r, nil }
func (r rawIndex) MediaType() (types.MediaType, error) { return types.OCIImageIndex, nil }

// Remote returns r as it is reached through src, and the go-containerregistry options with src's
// credentials, trust and client certificate. They can be used to read or write any image or index
// there, as chalkbuild copy does.
func Remote(r name.Reference, src Source) (name.Reference, []remote.Option, error) {
	s, err := newSource(r, src)
	if err != nil {
		return nil, nil, err
	}
	return s.ref, s.opts, nil
}

// Artifact is a chalkos image in a registry, pinned to the digest of its root manifest. It has the
// image's format, header and contract, and the contract's metadata.json.
type Artifact struct {
	// Format is the image's format.
	Format Format
	// Reference is the image's repository and root manifest digest, repository@sha256:…. For a
	// container image, the root is the runnable manifest, which docker run and the cluster files
	// use.
	Reference string
	// Index is repository@sha256:… for the index, if the reference that was read is one. It is
	// empty if the reference is the image itself.
	Index string
	// ContractReference is repository@sha256:… for the contract manifest of a container image,
	// which is a referrer of the root. It is empty for a node image, whose root contains the
	// contract.
	ContractReference string
	Header            Header
	Contract          Contract
	Metadata          schema.Metadata
	// ContractDigest is the digest of the contract layer. The runnable manifest of a container
	// image pins it.
	ContractDigest v1.Hash
	// Manifest is the manifest with the contract layer. For a node image that is the root, in which
	// Descriptor looks up the layers.
	Manifest v1.Manifest
}

// Descriptor returns the digest and size of a node image's layer of the given media type. It
// refuses an image that is not in the disk format, because nodes do not install its layers.
func (a *Artifact) Descriptor(mediaType types.MediaType) (v1.Descriptor, error) {
	if a.Format != DiskFormat {
		return v1.Descriptor{}, fmt.Errorf("it is an image of the %s format; a node installs images of the disk format", formatName(a.Format))
	}
	return find(&a.Manifest, mediaType)
}

// Read is ReadFor with the default architecture, arch.Default.
func Read(ctx context.Context, ref string, sources []Source) (*Artifact, error) {
	return ReadFor(ctx, ref, arch.Default, sources)
}

// ReadFor resolves ref, a tag or a digest, to the digest of its manifest, and reads the header and
// the contract layer of the chalkos image there. It uses the first of sources that serves them.
// Without sources, it uses KeychainSource. The artifact's Reference always has the repository from
// ref, never a mirror's.
//
// If ref is an index, ReadFor reads its image for architecture. If ref is a single image, it ignores
// architecture, and the node refuses an image it cannot run.
//
// Like Pull, it skips a source that cannot be reached, answers 401, 403, 404, 429 or 5xx, or gives
// no answer within sourceTimeout. The last source's error lists every source that was skipped.
//
// ReadFor resolves the image through its format (see Format). It refuses a manifest of no supported
// format, a header whose platform belongs to another format, and a contract whose metadata.json
// describes another image than the header.
func ReadFor(ctx context.Context, ref, architecture string, sources []Source) (*Artifact, error) {
	r, err := ParseReference(ref)
	if err != nil {
		return nil, err
	}
	if len(sources) == 0 {
		s, err := KeychainSource(ref)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", ref, err)
		}
		sources = []Source{s}
	}
	var passed []string
	for i, s := range sources {
		src, err := newSource(r, s)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", ref, err)
		}
		sctx, cancel := context.WithTimeout(ctx, sourceTimeout)
		a, err := readFrom(sctx, r, architecture, src)
		timedOut := err != nil && sctx.Err() != nil && ctx.Err() == nil && errors.Is(err, context.DeadlineExceeded)
		cancel()
		if err == nil {
			return a, nil
		}
		if timedOut {
			err = fmt.Errorf("no answer from %s within %v: %w", src.name, sourceTimeout, err)
		}
		if i == len(sources)-1 || ctx.Err() != nil || !(timedOut || passable(err)) {
			return nil, after(err, passed)
		}
		passed = append(passed, passedOver(src, err))
	}
	return nil, fmt.Errorf("%s: no source to read from", ref)
}

// readFrom reads the image r from one source, for ReadFor. Errors from the registry's answers
// contain their URL; the others contain r.
func readFrom(ctx context.Context, r name.Reference, architecture string, src source) (*Artifact, error) {
	desc, err := src.puller.Get(ctx, src.ref)
	if err != nil {
		return nil, err
	}
	index := ""
	if desc.MediaType.IsIndex() {
		index = r.Context().Digest(desc.Digest.String()).String()
		im, err := v1.ParseIndexManifest(bytes.NewReader(desc.Manifest))
		if err != nil {
			return nil, fmt.Errorf("%s: %w", r, err)
		}
		entry, err := selectManifest(im, architecture)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", r, err)
		}
		if desc, err = src.puller.Get(ctx, src.ref.Context().Digest(entry.Digest.String())); err != nil {
			return nil, err
		}
	}
	root, err := imageOf(desc)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", r, err)
	}
	ms, err := Resolve(ctx, RemoteStore(src.ref.Context(), src.opts), root)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", r, err)
	}
	if index != "" && ms.Header.Architecture != architecture {
		return nil, fmt.Errorf("%s: its index names an image for %s that is built for %s", r, architecture, ms.Header.Architecture)
	}
	a, err := artifactOf(r.Context(), ms)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", r, err)
	}
	a.Index = index
	return a, nil
}

// artifactOf returns the Artifact for ms. Its references use repo, never a mirror's repository.
func artifactOf(repo name.Repository, ms *Manifests) (*Artifact, error) {
	root, err := ms.Root.Digest()
	if err != nil {
		return nil, err
	}
	cd, err := ms.ContractManifest.Digest()
	if err != nil {
		return nil, err
	}
	m, err := ms.ContractManifest.Manifest()
	if err != nil {
		return nil, err
	}
	a := &Artifact{
		Format:         ms.Format,
		Reference:      repo.Digest(root.String()).String(),
		Header:         ms.Header,
		Contract:       ms.Contract,
		Metadata:       ms.Metadata,
		ContractDigest: ms.ContractDigest,
		Manifest:       *m,
	}
	if cd != root {
		a.ContractReference = repo.Digest(cd.String()).String()
	}
	return a, nil
}

// FetchManifests reads an image, referenced by digest, with every manifest of its format through
// src. Pulling an image into a layout uses it. go-containerregistry checks each manifest against
// its digest when it fetches it.
func FetchManifests(ctx context.Context, ref string, src Source) (*Manifests, error) {
	d, err := name.NewDigest(ref, name.StrictValidation)
	if err != nil {
		return nil, fmt.Errorf("%q is no image reference by digest, repository@sha256:…: %w", ref, err)
	}
	s, err := newSource(d, src)
	if err != nil {
		return nil, err
	}
	desc, err := s.puller.Get(ctx, s.ref)
	if err != nil {
		return nil, err
	}
	root, err := imageOf(desc)
	if err != nil {
		return nil, err
	}
	return Resolve(ctx, RemoteStore(s.ref.Context(), s.opts), root)
}

// imageOf returns the image for a descriptor. It refuses an index, which has several.
func imageOf(desc *remote.Descriptor) (v1.Image, error) {
	if !desc.MediaType.IsImage() {
		return nil, fmt.Errorf("it is a %s, not an image manifest; name one image by its digest", desc.MediaType)
	}
	return desc.Image()
}

// contractOf reads img's contract layer and refuses one whose metadata.json describes another image
// than h.
func contractOf(img v1.Image, h Header) (Contract, schema.Metadata, error) {
	c, err := ReadContract(img)
	if err != nil {
		return Contract{}, schema.Metadata{}, err
	}
	md, err := schema.ParseMetadata(c.Metadata)
	if err == nil {
		err = describes(md, h)
	}
	if err != nil {
		return Contract{}, schema.Metadata{}, fmt.Errorf("the contract layer's %w", err)
	}
	return c, md, nil
}

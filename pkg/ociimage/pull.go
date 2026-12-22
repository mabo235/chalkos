package ociimage

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/types"

	"github.com/chalkos-dev/chalkos/pkg/imagepart"
)

// manifestTimeout limits the fetch of a pulled image's manifest and header from all its sources
// together. The layers have no such limit, as long as their source keeps sending data.
const manifestTimeout = 2 * time.Minute

// stallTimeout is how long a layer's fetch may wait for data from its source before it is
// cancelled.
var stallTimeout = 2 * time.Minute

// sourceTimeout limits the fetch of the manifest, the header and, for Contract, the contract layer
// from one source. After that the next source is tried. manifestTimeout limits all sources
// together.
var sourceTimeout = 30 * time.Second

// Part is a layer to pull: its media type and the part of the image it contains.
type Part struct {
	MediaType types.MediaType
	imagepart.Part
}

// Pull reads the parts of a chalkos image, given by digest, as one stream. The parts follow each
// other as in an image streamed for an install or an upgrade. Every error names the reference.
//
//   - The first read fetches the manifest and the header. Contract fetches them earlier, together
//     with the contract layer, for an install that needs the contract before it reads a part. Both
//     refuse an image with another header, or without a layer that has the media type, size and
//     SHA-256 of each part.
//   - The image comes from the first source that serves the manifest, the header and, for Contract,
//     the contract layer. The mirrors are tried in order, then the registry. A source is skipped if
//     it cannot be reached, answers 401, 403, 404, 429 or 5xx, or gives no answer within
//     sourceTimeout. Other errors, such as a digest mismatch, fail the pull.
//   - A layer is fetched once the previous one has been read to its end. The fetch starts at the
//     source of the manifest and skips sources by the same rules. The layer ends after exactly its
//     part's size, once go-containerregistry has checked its digest.
//   - A layer's fetch is cancelled if its source sends no data for stallTimeout. If this happens
//     while the layer is being opened, the next source is tried.
type Pull struct {
	ctx context.Context
	ref name.Digest
	// sources are where the image is fetched from, in order. src is the index of the one that
	// served the manifest; each layer's fetch starts there.
	sources []source
	src     int
	want    Header
	parts   []Part
	// next is the index of the part to read next. checked is set once the manifest was checked.
	next    int
	checked bool
	// cur is the layer being read; nil between layers.
	cur *pullLayer
	// err is the error of a failed read. Every later read returns it.
	err error
}

// pullLayer is the fetch of one layer of a Pull.
type pullLayer struct {
	rc io.ReadCloser
	// left is how many bytes of the layer's part have not been read yet.
	left int64
	// ctx is the fetch's context and cancel cancels it with a cause. stall cancels it with the
	// cause stalled once the source has sent no data for stallTimeout.
	ctx     context.Context
	cancel  context.CancelCauseFunc
	stall   *time.Timer
	stalled error
}

// NewPull returns a Pull of the given parts of the image at ref, from the sources in order. ref
// must name a manifest by digest. ctx applies to every fetch.
func NewPull(ctx context.Context, ref string, sources []Source, want Header, parts []Part) (*Pull, error) {
	d, err := name.NewDigest(ref, name.StrictValidation)
	if err != nil {
		return nil, fmt.Errorf("%q is no image reference by digest, repository@sha256:…: %w", ref, err)
	}
	if len(sources) == 0 {
		return nil, fmt.Errorf("pull %s: no source to pull from", ref)
	}
	p := &Pull{ctx: ctx, ref: d, want: want, parts: parts}
	for _, s := range sources {
		src, err := newSource(d, s)
		if err != nil {
			return nil, fmt.Errorf("pull %s: %w", ref, err)
		}
		p.sources = append(p.sources, src)
	}
	return p, nil
}

func (p *Pull) Read(b []byte) (int, error) {
	if p.err != nil {
		return 0, p.err
	}
	n, err := p.read(b)
	if err != nil && err != io.EOF {
		p.err = err
	}
	return n, err
}

// read is Read without the check for an earlier error.
func (p *Pull) read(b []byte) (int, error) {
	if p.cur == nil {
		if p.next == len(p.parts) {
			return 0, io.EOF
		}
		if err := p.open(); err != nil {
			return 0, err
		}
	}
	part, l := p.parts[p.next], p.cur
	if int64(len(b)) > l.left {
		b = b[:l.left]
	}
	l.stall.Reset(stallTimeout)
	n, err := l.rc.Read(b)
	l.left -= int64(n)
	if l.left == 0 && err == nil {
		err = l.end()
	}
	l.stall.Stop()
	switch {
	case err == io.EOF && l.left == 0:
	case err == io.EOF:
		return n, fmt.Errorf("pull %s: the %s layer ends after %d of %d bytes", p.ref, part.MediaType, part.Size-l.left, part.Size)
	case err != nil:
		if errors.Is(err, errTooLong) {
			return n, fmt.Errorf("pull %s: the %s layer is longer than %d bytes", p.ref, part.MediaType, part.Size)
		}
		if context.Cause(l.ctx) == l.stalled {
			return n, l.stalled
		}
		return n, fmt.Errorf("pull %s: the %s layer: %w", p.ref, part.MediaType, err)
	default:
		return n, nil
	}
	p.Close()
	p.next++
	return n, nil
}

// errTooLong means that a layer is longer than its part.
var errTooLong = errors.New("the layer is longer than its part")

// end checks that the layer ends after the bytes of its part and then returns io.EOF.
// go-containerregistry returns io.EOF only once the layer's digest matched.
func (l *pullLayer) end() error {
	var one [1]byte
	for {
		n, err := l.rc.Read(one[:])
		if n > 0 {
			return errTooLong
		}
		if err != nil {
			return err
		}
	}
}

// Skip skips the next n bytes. Parts that are skipped completely and not opened yet are not
// fetched. The rest is read and discarded.
func (p *Pull) Skip(n int64) error {
	for p.cur == nil && p.next < len(p.parts) && p.parts[p.next].Size <= n {
		n -= p.parts[p.next].Size
		p.next++
	}
	_, err := io.CopyN(io.Discard, p, n)
	return err
}

// Close closes the layer being read.
func (p *Pull) Close() error {
	if p.cur == nil {
		return nil
	}
	l := p.cur
	p.cur = nil
	l.stall.Stop()
	err := l.rc.Close()
	l.cancel(nil)
	return err
}

// open checks the image, the first time only, and opens the layer of the next part. The layer's
// fetch is cancelled once its source sends no data for stallTimeout.
func (p *Pull) open() error {
	if !p.checked {
		if err := p.image(nil); err != nil {
			return fmt.Errorf("pull %s: %w", p.ref, err)
		}
		p.checked = true
	}
	part := p.parts[p.next]
	var passed []string
	for i := p.src; i < len(p.sources); i++ {
		s := p.sources[i]
		ctx, cancel := context.WithCancelCause(p.ctx)
		stalled := fmt.Errorf("no data from %s for %v while pulling the %s layer of %s", s.name, stallTimeout, part.MediaType, p.ref)
		stall := time.AfterFunc(stallTimeout, func() { cancel(stalled) })
		l, err := s.puller.Layer(ctx, s.ref.Context().Digest("sha256:"+hex.EncodeToString(part.SHA256)))
		var rc io.ReadCloser
		if err == nil {
			rc, err = l.Compressed()
		}
		stall.Stop()
		if err == nil {
			p.cur = &pullLayer{rc: rc, left: part.Size, ctx: ctx, cancel: cancel, stall: stall, stalled: stalled}
			return nil
		}
		if context.Cause(ctx) == stalled {
			err = stalled
		}
		cancel(nil)
		if i < len(p.sources)-1 && p.ctx.Err() == nil && (err == stalled || passable(err)) {
			passed = append(passed, passedOver(s, err))
			continue
		}
		if err == stalled {
			return after(stalled, passed)
		}
		return fmt.Errorf("pull %s: the %s layer: %w", p.ref, part.MediaType, after(err, passed))
	}
	return fmt.Errorf("pull %s: no source to pull from", p.ref)
}

// image fetches the manifest and the header from the first source that serves them, and refuses
// them unless they match p.want and p.parts. It skips sources as described for Pull. If use is set,
// it reads more of the image within that source's timeout. The layers are then fetched from that
// source first.
func (p *Pull) image(use func(v1.Image) error) error {
	ctx, cancel := context.WithTimeout(p.ctx, manifestTimeout)
	defer cancel()
	var passed []string
	for i, s := range p.sources {
		sctx, scancel := context.WithTimeout(ctx, sourceTimeout)
		err := p.imageFrom(sctx, s, use)
		timedOut := err != nil && sctx.Err() != nil && ctx.Err() == nil && errors.Is(err, context.DeadlineExceeded)
		scancel()
		if err == nil {
			p.src = i
			return nil
		}
		if timedOut {
			err = fmt.Errorf("no answer from %s within %v: %w", s.name, sourceTimeout, err)
		}
		if i == len(p.sources)-1 || ctx.Err() != nil || !(timedOut || passable(err)) {
			return after(err, passed)
		}
		passed = append(passed, passedOver(s, err))
	}
	return errors.New("no source to pull from")
}

func (p *Pull) imageFrom(ctx context.Context, s source, use func(v1.Image) error) error {
	desc, err := s.puller.Get(ctx, s.ref)
	if err != nil {
		return err
	}
	img, err := imageOf(desc)
	if err != nil {
		return err
	}
	m, err := img.Manifest()
	if err != nil {
		return err
	}
	f, err := FormatOf(m)
	if err != nil {
		return err
	}
	if f != DiskFormat {
		return fmt.Errorf("it is an image of the %s format; a node installs images of the disk format", f.Name())
	}
	h, err := ReadHeader(img)
	if err != nil {
		return err
	}
	if h != p.want {
		return fmt.Errorf("its header describes %+v, but the image to install is %+v", h, p.want)
	}
	for _, part := range p.parts {
		d, err := find(m, part.MediaType)
		if err != nil {
			return err
		}
		if want := "sha256:" + hex.EncodeToString(part.SHA256); d.Digest.String() != want || d.Size != part.Size {
			return fmt.Errorf("its %s layer is %s of %d bytes, but the image to install has %s of %d", part.MediaType, d.Digest, d.Size, want, part.Size)
		}
	}
	if use == nil {
		return nil
	}
	return use(img)
}

// Contract checks the image like the first read and reads its contract layer in the disk format. It
// refuses a metadata.json that describes another image and a contract without repart definitions.
// Later reads do not fetch the manifest again.
func (p *Pull) Contract() (Contract, error) {
	var c Contract
	err := p.image(func(img v1.Image) (err error) {
		ms, err := DiskFormat.Resolve(p.ctx, nil, img)
		if err == nil {
			c = ms.Contract
		}
		return err
	})
	if err != nil {
		return Contract{}, fmt.Errorf("pull %s: %w", p.ref, err)
	}
	p.checked = true
	return c, nil
}

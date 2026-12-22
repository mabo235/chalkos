package chalkctl

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"golang.org/x/term"

	nodev1 "github.com/chalkos-dev/chalkos/pkg/api/node/v1"
	"github.com/chalkos-dev/chalkos/pkg/fleet"
	"github.com/chalkos-dev/chalkos/pkg/image"
	"github.com/chalkos-dev/chalkos/pkg/orchestration"
	"github.com/chalkos-dev/chalkos/pkg/sdk"
	"github.com/chalkos-dev/chalkos/pkg/sdk/deliver"
	"github.com/chalkos-dev/chalkos/pkg/sdk/engine"
	sdkflavor "github.com/chalkos-dev/chalkos/pkg/sdk/flavor"
	"github.com/chalkos-dev/chalkos/pkg/statusview"
)

// diskImage is the disk image that install and upgrade send: its parts, the UKI and the boot
// loader, and the header that describes them to the nodes.
type diskImage struct {
	*image.Parts
	// header describes the image to the nodes.
	header *nodev1.ImageHeader
	// contract says what config the image accepts. It comes from the image's directory or its
	// contract layer, and chalkctl checks the cluster files' config against it.
	contract *sdk.Contract
	// definitions is the directory with the image's repart definitions for its system region.
	definitions string
	// source is where the node pulls the image's parts from. It is an image in a registry, or nil
	// when chalkctl streams the parts.
	source *nodev1.ImageSource
	// path is the image directory or raw image that was read. It is empty for an image in a
	// registry.
	path string
}

// openImage reads an image and its contract for install or upgrade. path is a raw image with
// repart-output.json beside it, or the output directory of nix build. install also needs
// bootLoader. Warnings go to stderr.
func openImage(ctx context.Context, flavors sdkflavor.Set, path string, bootLoader bool, stderr io.Writer) (_ *diskImage, err error) {
	p, raw, definitions, err := openParts(path, bootLoader)
	if err != nil {
		return nil, err
	}
	img := &diskImage{Parts: p, definitions: definitions, path: path}
	defer func() {
		if err != nil {
			img.Close()
		}
	}()
	// Check this here, because the node would refuse the UKI only after receiving the whole image.
	if err := img.Info.CheckImageVersion(); err != nil {
		return nil, fmt.Errorf("the image's UKI: %w", err)
	}
	if img.Info.Name() == "" || img.Info.Platform() == "" {
		return nil, errors.New("the image names no image name or platform in its os-release; it is no node image")
	}
	h := &nodev1.ImageHeader{
		ImageId:      img.Info.ID(),
		Platform:     img.Info.Platform(),
		RootHash:     img.Store.RootHash,
		Architecture: img.Architecture,
	}
	h.Revision, h.Tag = provenance(filepath.Dir(raw), img.Store.RootHash, stderr)
	if h.Store, err = sum(img.Store.Data); err != nil {
		return nil, err
	}
	if h.HashTree, err = sum(img.Store.HashTree); err != nil {
		return nil, err
	}
	if h.Uki, err = sumFile(img.UKI); err != nil {
		return nil, err
	}
	if bootLoader {
		if h.BootLoader, err = sumFile(img.BootLoader); err != nil {
			return nil, err
		}
	}
	img.header = h
	c, err := imageContract(flavors, filepath.Dir(raw))
	if err != nil {
		return nil, err
	}
	c.Platform = img.Info.Platform()
	img.contract = &c
	return img, nil
}

func sum(r io.Reader) (*nodev1.ImagePart, error) {
	h := sha256.New()
	n, err := io.Copy(h, r)
	if err != nil {
		return nil, err
	}
	return &nodev1.ImagePart{Size: uint64(n), Sha256: h.Sum(nil)}, nil
}

// sumFile returns the size and SHA-256 of a file.
func sumFile(path string) (*nodev1.ImagePart, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return sum(f)
}

// Close closes the image's parts. An image in a registry has none.
func (img *diskImage) Close() error {
	if img.Parts == nil {
		return nil
	}
	return img.Parts.Close()
}

// ociImage is openImage for an image in a registry, which the node pulls itself.
func ociImage(flavors sdkflavor.Set, nc *fleet.NodeConfig, bootLoader bool) (*diskImage, error) {
	r, err := deliver.OpenRegistryImage(flavors, nc, bootLoader)
	if err != nil {
		return nil, err
	}
	c := r.Contract()
	return &diskImage{header: r.Header(), contract: &c, source: r.Source()}, nil
}

var (
	_ engine.Image  = (*diskImage)(nil)
	_ deliver.Given = (*diskImage)(nil)
)

// Contract returns what config the image accepts.
func (img *diskImage) Contract() sdk.Contract { return *img.contract }

// ImageName and Platform return the name and platform in the image's UKI. They must not be called
// for an image in a registry, which has no parts.
func (img *diskImage) ImageName() string { return img.Info.Name() }
func (img *diskImage) Platform() string  { return img.Info.Platform() }

func (img *diskImage) Header() *nodev1.ImageHeader { return img.header }
func (img *diskImage) Source() *nodev1.ImageSource { return img.source }

// Facts returns the flavor facts in the image's contract, or nil if there are none.
func (img *diskImage) Facts() []byte {
	if img.contract == nil {
		return nil
	}
	return img.contract.Facts
}

// Bundle returns the orchestration descriptor and hook table in the image's contract, or nil if
// there are none.
func (img *diskImage) Bundle() (*orchestration.Bundle, error) {
	if img.contract == nil {
		return nil, nil
	}
	return orchestration.Load(img.contract.Orchestration, img.contract.Hooks)
}

// Origin returns the image directory or raw image that was read, or the reference of an image in a
// registry.
func (img *diskImage) Origin() string {
	if img.path != "" {
		return img.path
	}
	return img.source.GetOci().GetReference()
}

// Size returns how many bytes of the image follow its header.
func (img *diskImage) Size() uint64 {
	h := img.header
	return h.Store.GetSize() + h.HashTree.GetSize() + h.Uki.GetSize() + h.BootLoader.GetSize()
}

// Stream returns the image's store, hash tree, UKI and boot loader in the form install and upgrade
// send.
func (img *diskImage) Stream() (io.Reader, func(), error) {
	u, err := os.Open(img.UKI)
	if err != nil {
		return nil, nil, err
	}
	data, tree := img.Store.Data, img.Store.HashTree
	readers := []io.Reader{io.NewSectionReader(data, 0, data.Size()), io.NewSectionReader(tree, 0, tree.Size()), u}
	closers := []io.Closer{u}
	if img.BootLoader != "" {
		b, err := os.Open(img.BootLoader)
		if err != nil {
			u.Close()
			return nil, nil, err
		}
		readers = append(readers, b)
		closers = append(closers, b)
	}
	return io.MultiReader(readers...), func() {
		for _, c := range closers {
			c.Close()
		}
	}, nil
}

// checkInstallImage checks that the image has the platform of the node's image in the cluster
// files. The image may have any name, because the installer checks the config against the image's
// own schemas.
func checkInstallImage(t *target, img *diskImage) error {
	_, md, err := t.cluster.Image(t.name)
	if err != nil {
		return err
	}
	if got := img.header.GetPlatform(); got != md.Platform {
		return fmt.Errorf("%s runs on %s; the image is built for %s", t.name, md.Platform, got)
	}
	return nil
}

// provenance returns the revision and tag from the metadata.json in dir, if that belongs to the
// image with rootHash. It warns on stderr when it ignores a metadata.json, but not when there is
// none.
func provenance(dir string, rootHash []byte, stderr io.Writer) (revision, tag string) {
	revision, tag, err := image.Provenance(dir, rootHash)
	if err != nil {
		fmt.Fprintf(stderr, "chalkctl: warning: ignoring %s, so the image has no revision and tag: %v\n", filepath.Join(dir, "metadata.json"), err)
	}
	return revision, tag
}

// openParts opens the parts of a raw image, following the repart-output.json beside it. path is the
// raw image or an image directory. definitions is the repart.d directory beside the raw image.
func openParts(path string, bootLoader bool) (p *image.Parts, raw, definitions string, err error) {
	if raw, err = image.FindRaw(path); err != nil {
		return nil, "", "", err
	}
	parts, err := image.ReadPartitions(filepath.Join(filepath.Dir(raw), "repart-output.json"))
	if err != nil {
		return nil, "", "", err
	}
	if p, err = image.OpenParts(raw, parts, bootLoader); err != nil {
		return nil, "", "", err
	}
	return p, raw, filepath.Join(filepath.Dir(raw), "repart.d"), nil
}

// dir returns the directory of the raw image, which also contains its metadata.json and contract.
func (img *diskImage) dir() string { return filepath.Dir(img.definitions) }

// Name returns how messages refer to the image: its root hash, revision and tag.
func (img *diskImage) Name() string {
	return statusview.ImageName(img.header.GetRootHash(), img.header.GetRevision(), img.header.GetTag())
}

// binarySize formats a number of bytes in MiB, or in GiB from 1 GiB, with one decimal.
func binarySize(n uint64) string {
	if n >= 1<<30 {
		return fmt.Sprintf("%.1f GiB", float64(n)/(1<<30))
	}
	return fmt.Sprintf("%.1f MiB", float64(n)/(1<<20))
}

// sendProgress returns the function that engine.SendChunks reports its progress to. While total
// bytes are sent to the node, it prints a line through say for each tenth. If standard output is
// not a terminal, as in CI, it returns nil, so that logs get no progress lines.
func (a *app) sendProgress(say func(format string, args ...any), name string, total uint64) func(sent uint64) {
	if !isTerminal(a.stdout) {
		return nil
	}
	return tenths(say, name, total)
}

// tenths returns a function that prints a line through say each time another tenth of total has
// been sent. It prints nothing for the last one.
func tenths(say func(format string, args ...any), name string, total uint64) func(sent uint64) {
	if total == 0 {
		return nil
	}
	var said uint64
	return func(sent uint64) {
		tenth := min(sent, total) * 10 / total
		if tenth <= said || tenth >= 10 {
			return
		}
		said = tenth
		say("%s: sent %d%%, %s of %s", name, tenth*10, binarySize(sent), binarySize(total))
	}
}

// isTerminal reports whether w is a terminal.
func isTerminal(w io.Writer) bool {
	f, ok := w.(*os.File)
	return ok && term.IsTerminal(int(f.Fd()))
}

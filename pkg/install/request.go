package install

import (
	"context"
	"errors"
	"fmt"
	"io"

	"github.com/chalkos-dev/chalkos/pkg/config/slot"
	"github.com/chalkos-dev/chalkos/pkg/fencefile"
	"github.com/chalkos-dev/chalkos/pkg/installstate"
	"github.com/chalkos-dev/chalkos/pkg/pki"
	"github.com/chalkos-dev/chalkos/pkg/storage"
	"github.com/chalkos-dev/chalkos/pkg/upgrade"
)

// Request has what both kinds of install need.
type Request struct {
	// Section is the identity's storage section.
	Section storage.Section
	// NodeCertificate is the node certificate followed by that of the node issuer, and NodeKey is
	// its key. chalkd serves with them once the node is installed. CA has the cluster CAs, which
	// issue the node issuers and the client certificates that chalkd accepts. All are PEM.
	NodeCertificate, NodeKey, CA []byte
	// Trust is the content of chalkd's trust.json: the node's cluster, the node issuers whose nodes
	// it accepts as peers, the trust generation, and the signed lists of refused peers. chalkd has
	// checked it against CA and the node certificate.
	Trust []byte
	// FallbackSecret becomes the second keyslot of every encrypted volume.
	FallbackSecret string
	// State has functions that write the node's materials, and the data that the image's flavor
	// derives from them, to the STATE mounted at stateDir. They run after the identity is written.
	// chalkd has checked the materials before the install. An install from the installer gets these
	// functions from its Check.
	State []func(stateDir string) error
	// Config is the node's config for the config slot of the installed image. It includes the
	// identity as delivered (JSON), which is stored unchanged. An install from the installer gets
	// it from its Check.
	Config slot.Stored
	// Images is the initial provenance record for STATE, in the format of chalkd/images.json. If it
	// is nil, none is written.
	Images []byte
	// Fence is the initial fence for STATE, stored at fencefile.Path. It is the token of the call
	// that installs the node, so that the node refuses older executors from its first boot. If it
	// is nil, none is written.
	Fence *fencefile.Record
	// Place, when set, writes the image for an install in place to the inactive slot, if it is not
	// the running one. It is called after the request passed its checks and before anything else
	// changes. It returns the config slot and the materials that this image's checker accepted. The
	// install then uses their storage section, Config and State, and checks the section again. If
	// Place returns an error, the install stops.
	Place func(ctx context.Context) (Checked, error)
	// ActivateImage, when set, makes the image from Place boot next. It is called once STATE has
	// the image's config slot, before the node is marked as installed. If it returns an error, the
	// install stops and can run again.
	ActivateImage func(ctx context.Context) error
}

// validate checks what both kinds of install need, before anything changes. It does not check the
// config, because only an install in place has it in the request.
func (r Request) validate() error {
	if _, ok := r.Section.Disks[storage.SystemDisk]; !ok {
		return errors.New("the identity's storage section has no system disk")
	}
	if err := r.Section.Validate(); err != nil {
		return err
	}
	switch r.Section.Encryption {
	case storage.EncryptionTPM2, storage.EncryptionNone:
	default:
		return fmt.Errorf("the identity's storage section has the unknown encryption policy %q", r.Section.Encryption)
	}
	if r.Section.Fallback != storage.FallbackNone && r.FallbackSecret == "" {
		return fmt.Errorf("the node's fallback is %s, but %s", r.Section.Fallback, storage.NoFallbackSecret)
	}
	if _, err := pki.ValidateClusterCABundle(string(r.CA)); err != nil {
		return fmt.Errorf("CA certificate: %w", err)
	}
	// If the node certificate did not chain through the node issuer to the cluster CA, the
	// installed node could not be reached. The dates are not checked, because the node's clock may
	// not be set yet.
	if _, err := r.nodeFile(); err != nil {
		return err
	}
	return nil
}

// nodeFile returns the content of the file from which chalkd loads its node certificate.
func (r Request) nodeFile() ([]byte, error) {
	return installstate.NodeFile(r.NodeCertificate, r.NodeKey, r.CA)
}

// PartsRequest is a request to install from the installer. The parts of the node's image are
// streamed and written to a target disk, which is laid out from the image's definitions.
type PartsRequest struct {
	Request
	// Target is the disk to install onto.
	Target storage.Ref
	// Image describes the node's image. Parts has its store, hash tree, UKI and boot loader, in
	// this order.
	Image upgrade.Header
	Parts io.Reader
	// SystemDefinitions are the repart definitions of the system region from the node's image, by
	// file name. They may differ from the installer's own, because each image chooses its partition
	// sizes.
	SystemDefinitions map[string]string
	// WipeDisk allows overwriting anything on the target, even an installed node.
	WipeDisk bool
	// Check lets the image's checker check the node's config. It is called once slot A has the
	// store and the ESP has the UKI, before STATE has any of the node's data and before the target
	// can boot. st is the store, mounted read-only through dm-verity. system is the NixOS system
	// that the UKI boots.
	//
	// Check returns the config slot and materials that the checker accepted. The install writes
	// them instead of Request.Config and Request.State. If Check returns an error, the install is
	// refused.
	Check func(ctx context.Context, st Store, system string) (Checked, error)
}

// Store is the store of an image that is not running, like upgrade.Store. Files are read by their
// paths in the image, and links are followed within the image. Dir returns where the image's
// /nix/store is on this machine.
type Store interface {
	ReadFile(name string) ([]byte, error)
	Resolve(name string) (string, error)
	Dir() string
}

// Checked is the config that an image's checker accepted: the config slot, with the identity from
// the checker, and the functions that write the materials. The materials were checked against that
// identity.
type Checked struct {
	Config slot.Stored
	State  []func(stateDir string) error
}

package chalkd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"

	"connectrpc.com/connect/v2"

	"github.com/chalkos-dev/chalkos/pkg/arch"
	"github.com/chalkos-dev/chalkos/pkg/chalkd/rpc"
	"github.com/chalkos-dev/chalkos/pkg/storeslot"
	"github.com/chalkos-dev/chalkos/pkg/upgrade"
)

// imageSlots are the two image slots on the node's boot disk. Upgrades, activations, image
// rollbacks and installs in place of a pulled image change them, and checks of staged config read
// them. bootDisk is the real implementation; tests have their own.
type imageSlots interface {
	// Install installs an upgrade's image with the upgrade's config and fallback secret, and stages
	// it. Unless stageOnly is set, it then activates the image if rpc.FenceStill(ctx) passes. If a
	// newer fencing token arrived during the upload, the activation is refused and the image stays
	// staged. If it arrived before the image's config slot is written, the slot stays as it is.
	//
	// It also returns the config it wrote to the image's slot. That is empty if no slot was
	// written, as for an image the node already runs or a known-good image that kept its config.
	Install(ctx context.Context, h upgrade.Header, config, secret string, stageOnly bool, image io.Reader) (upgrade.Result, imageConfig, error)
	// Activate makes the staged image with this root hash boot next, see upgrade.Node.Activate.
	Activate(ctx context.Context, rootHash []byte) (upgrade.Result, error)
	// Deactivate undoes Activate for the staged image with this root hash, see
	// upgrade.Node.Deactivate.
	Deactivate(ctx context.Context, rootHash []byte) (alreadyInactive bool, err error)
	// Reactivate makes the image in the inactive slot with this root hash boot next again, for a
	// rollback. record is called after the rollback's checks passed and before the image is staged,
	// see upgrade.Node.Rollback.
	Reactivate(ctx context.Context, rootHash []byte, record func() error) (upgrade.Result, error)
	// Read opens the store of an image in the inactive slot and passes it to read, with the image's
	// NixOS system. The caller must hold s.mu, because bootDisk reads the partition table under
	// that lock.
	Read(ctx context.Context, rootHash []byte, read func(st imageStore, system string) error) error
	// Place writes the image pulled by an install in place into the inactive slot and stages it,
	// like Install with stageOnly. check makes the image's checker check the config, given the
	// store st and its NixOS system. It also runs for an image that is already in the slot.
	//
	// The caller, the server's Install, holds s.mu but not s.upgrading. That is safe because
	// Upgrade, ActivateImage, RollbackImage and trials run only in normal mode, and Install only in
	// maintenance mode.
	Place(ctx context.Context, h upgrade.Header, check func(st imageStore, system string) error, image io.Reader) (upgrade.Result, error)
	// ActivatePlaced makes the image staged by Place boot next, like Activate. STATE must already
	// have its config slot. The caller holds s.mu, as for Place.
	ActivatePlaced(ctx context.Context, rootHash []byte) (upgrade.Result, error)
}

// imageSlots returns the slots a test set, or the boot disk's.
func (s *Server) imageSlots() imageSlots {
	if s.slots != nil {
		return s.slots
	}
	return bootDisk{s}
}

// bootDisk is the node's boot disk. An upgrade.Node changes its image slots.
type bootDisk struct{ s *Server }

func (d bootDisk) Install(ctx context.Context, h upgrade.Header, text, secret string, stageOnly bool, image io.Reader) (upgrade.Result, imageConfig, error) {
	s := d.s
	n, err := d.installNode(ctx)
	if err != nil {
		return upgrade.Result{}, imageConfig{}, err
	}
	var staged imageConfig
	// The client cannot cancel the check's context, just like the disk steps around it.
	n.CheckStore = func(ctx context.Context, st upgrade.Store) error {
		c, err := s.stageConfig(ctx, st, st.Toplevel, h.Platform, h.RootHash, text, secret)
		if err != nil {
			return checkError(err)
		}
		staged = c
		return nil
	}
	install := n.Upgrade
	if stageOnly {
		install = n.Install
	}
	res, err := install(ctx, h, image)
	return res, staged, err
}

// checkError converts the error of an image's config check for upgrade.Node.CheckStore. A refusal
// has the code of a failed precondition or an invalid argument and becomes an upgrade.CheckError.
// Any other error, such as a checker that did not finish, means that the check failed to run. The
// same goes for a supersededError.
func checkError(err error) error {
	if _, ok := errors.AsType[*supersededError](err); ok {
		return err
	}
	switch domainCodes.Of(err) {
	case connect.CodeFailedPrecondition, connect.CodeInvalidArgument:
		return &upgrade.CheckError{Err: err}
	}
	return err
}

// installNode returns the node that Install changes. It activates the written image only if the
// call's token is still the newest.
func (d bootDisk) installNode(ctx context.Context) (*upgrade.Node, error) {
	n, err := d.s.upgradeNode()
	if err != nil {
		return nil, err
	}
	n.CheckStaged = func([]byte) error { return rpc.FenceStill(ctx) }
	return n, nil
}

func (d bootDisk) Activate(ctx context.Context, rootHash []byte) (upgrade.Result, error) {
	n, err := d.s.upgradeNode()
	if err != nil {
		return upgrade.Result{}, err
	}
	n.CheckStaged = d.s.checkStagedSlot
	return n.Activate(ctx, rootHash)
}

func (d bootDisk) Deactivate(ctx context.Context, rootHash []byte) (bool, error) {
	n, err := d.s.upgradeNode()
	if err != nil {
		return false, err
	}
	return n.Deactivate(ctx, rootHash)
}

func (d bootDisk) Reactivate(ctx context.Context, rootHash []byte, record func() error) (upgrade.Result, error) {
	n, err := d.s.upgradeNode()
	if err != nil {
		return upgrade.Result{}, err
	}
	return n.Rollback(ctx, rootHash, d.s.rolledBackTo(), record)
}

func (d bootDisk) Read(ctx context.Context, rootHash []byte, read func(st imageStore, system string) error) error {
	n, err := d.s.upgradeNodeLocked()
	if err != nil {
		return err
	}
	return n.ReadImage(ctx, rootHash, func(st upgrade.Store) error { return read(st, st.Toplevel) })
}

func (d bootDisk) Place(ctx context.Context, h upgrade.Header, check func(st imageStore, system string) error, image io.Reader) (upgrade.Result, error) {
	n, err := d.s.upgradeNodeLocked()
	if err != nil {
		return upgrade.Result{}, err
	}
	n.CheckStore = func(_ context.Context, st upgrade.Store) error { return checkError(check(st, st.Toplevel)) }
	return n.Install(ctx, h, image)
}

func (d bootDisk) ActivatePlaced(ctx context.Context, rootHash []byte) (upgrade.Result, error) {
	n, err := d.s.upgradeNodeLocked()
	if err != nil {
		return upgrade.Result{}, err
	}
	n.CheckStaged = d.s.keepsStagedSlot
	return n.Activate(ctx, rootHash)
}

// upgradeNode returns the node that an upgrade changes. It reads and changes the boot disk's
// partition table under s.mu, because ApplyConfig and ResetVolume change that disk's partitions
// under the same lock.
func (s *Server) upgradeNode() (*upgrade.Node, error) {
	n, err := s.upgradeNodeLocked()
	if err != nil {
		return nil, err
	}
	n.TableLock = &s.mu
	return n, nil
}

// upgradeNodeLocked is upgradeNode for a caller that already holds s.mu.
func (s *Server) upgradeNodeLocked() (*upgrade.Node, error) {
	boot, err := s.Host.ResolvePath(s.Paths.BootDisk)
	if err != nil {
		return nil, fmt.Errorf("find the disk the node booted from: %w", err)
	}
	return &upgrade.Node{
		Run:           s.Run,
		Ops:           s.hostOps(),
		Disk:          boot.Device,
		ESP:           s.Paths.ESP,
		EFIVars:       s.Paths.EFIVars,
		Cmdline:       s.Paths.Cmdline,
		StoreMount:    filepath.Join(s.Paths.RunDir, "upgrade-store"),
		OSRelease:     readOSRelease(s.Paths.OSRelease),
		Architecture:  arch.Native().Name,
		OpenPartition: storeslot.OpenPartition,
	}, nil
}

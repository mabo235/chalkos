package install

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"strings"

	"github.com/chalkos-dev/chalkos/pkg/arch"
	"github.com/chalkos-dev/chalkos/pkg/repartdef"
	"github.com/chalkos-dev/chalkos/pkg/storage"
	"github.com/chalkos-dev/chalkos/pkg/storage/gpt"
	"github.com/chalkos-dev/chalkos/pkg/storage/hostops"
	"github.com/chalkos-dev/chalkos/pkg/storeslot"
)

// classify reports whether the target must be laid out anew, which is the case if it is empty or
// the request wipes it. An earlier attempt on the target is continued. Anything else is refused,
// with an error that says what is on the disk.
//
// Slot A may have another image, for example after a refused check. The install overwrites it as
// long as STATE has neither an installed node nor a config slot.
func (i *Installer) classify(ctx context.Context, target storage.BlockDisk, l repartdef.Layout, req PartsRequest) (bool, error) {
	if req.WipeDisk {
		return true, nil
	}
	props, err := hostops.Probe(ctx, i.Run, target.Device)
	if err != nil {
		return false, err
	}
	if len(props) == 0 {
		return true, nil
	}
	if props["PTTYPE"] != "gpt" || props["TYPE"] != "" {
		return false, fmt.Errorf("the target disk %s carries data (%s); pass --wipe-disk to replace it", target, strings.TrimSpace(props["PTTYPE"]+" "+props["TYPE"]))
	}
	table, err := i.readTable(ctx, target.Device)
	if err != nil {
		return false, err
	}
	if len(table.Partitions) == 0 {
		return true, nil
	}
	if err := checkLayout(l, table, req.Section); err != nil {
		return false, fmt.Errorf("the target disk %s is not one an earlier install of this image left: %w; pass --wipe-disk to replace it", target, err)
	}
	pairs, err := storeslot.StoreSlots(target.String(), table.Partitions)
	if err != nil {
		return false, err
	}
	configured, err := i.checkState(ctx, target, table)
	if err != nil {
		return false, err
	}
	if a := pairs[0]; a.Label() != "" && !a.Holds(req.Image.RootHash) {
		if configured {
			return false, fmt.Errorf("slot A of the target disk %s holds the store %s of another image, whose config STATE holds; pass --wipe-disk to replace it", target, a.Label())
		}
		log.Printf("slot A of %s holds the store %s of another image, which no installed node boots; writing this image over it", target, a.Label())
	}
	log.Printf("continuing the install on %s", target)
	return false, nil
}

// refuseBootDisk refuses the disk that the installer runs from. The install continues if there is
// no boot disk link, or if the link leads to a device that is not a disk, such as the loop device
// of the installer's ISO on a CD-ROM. The target is a disk, so it cannot be that device. If the
// link cannot be resolved for another reason, the install is refused.
func (i *Installer) refuseBootDisk(target storage.BlockDisk) error {
	boot, err := i.Host.ResolvePath(i.BootDisk)
	if err != nil {
		link := filepath.Join(i.Host.DevRoot, strings.TrimPrefix(i.BootDisk, "/dev/"))
		if _, lerr := os.Lstat(link); errors.Is(lerr, fs.ErrNotExist) {
			return nil
		}
		if dev, lerr := filepath.EvalSymlinks(link); lerr == nil && storage.Virtual(filepath.Base(dev)) {
			return nil
		}
		return fmt.Errorf("find the disk the installer runs from: %w", err)
	}
	if boot.Name == target.Name {
		return fmt.Errorf("the target disk %s is the disk the installer runs from", target)
	}
	return nil
}

// describe describes a partition found on the target.
func describe(p gpt.Partition) string {
	if p.Type == gpt.TypeESP {
		return "ESP"
	}
	if _, verity, ok := arch.ByStoreType(p.Type); ok {
		if verity {
			return "chalkos store verity"
		}
		return "chalkos store"
	}
	if p.Type != storage.PartitionType(p.Name) {
		return fmt.Sprintf("type %s, label %q", p.Type, p.Name)
	}
	switch p.Name {
	case stateLabel:
		return "chalkos STATE"
	case "var":
		return "chalkos VAR"
	default:
		return "chalkos volume " + p.Name
	}
}

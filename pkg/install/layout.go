package install

import (
	"fmt"
	"strings"

	"github.com/chalkos-dev/chalkos/pkg/arch"
	"github.com/chalkos-dev/chalkos/pkg/repartdef"
	"github.com/chalkos-dev/chalkos/pkg/storage"
	"github.com/chalkos-dev/chalkos/pkg/storage/gpt"
	"github.com/chalkos-dev/chalkos/pkg/upgrade"
)

// checkLayout returns an error if the disk's partitions differ from those expected from the layout
// and the node's system disk volumes. The layout's partitions must come first, with their types and
// order, and with the labels and sizes that the definitions set. After them there may only be
// volumes of the system disk, which the install creates once STATE is open.
func checkLayout(l repartdef.Layout, t partitionTable, section storage.Section) error {
	if len(t.Partitions) < len(l) {
		return fmt.Errorf("it carries %s, fewer partitions than the image's %d", describeAll(t.Partitions), len(l))
	}
	for n, d := range l {
		p := t.Partitions[n]
		switch {
		case p.Type != d.Type:
			return fmt.Errorf("its partition %d (%s) is not of the type %s that %s gives", p.Number, describe(p), d.Type, d.File)
		case d.Label != "" && p.Name != d.Label:
			return fmt.Errorf("its partition %d (%s) is not labelled %q as %s says", p.Number, describe(p), d.Label, d.File)
		case d.Size != 0 && p.Bytes() != d.Size:
			return fmt.Errorf("its partition %d (%s) has %d bytes, not the %d of %s", p.Number, describe(p), p.Bytes(), d.Size, d.File)
		}
	}
	volumes := map[string]bool{}
	for _, v := range section.Volumes {
		if v.Disk == storage.SystemDisk {
			volumes[v.Label] = true
		}
	}
	for _, p := range t.Partitions[len(l):] {
		if !volumes[p.Name] || p.Type != storage.PartitionType(p.Name) {
			return fmt.Errorf("its partition %d (%s) is no volume of the node's system disk", p.Number, describe(p))
		}
	}
	return nil
}

// describeAll describes the partitions found on a disk.
func describeAll(parts []gpt.Partition) string {
	if len(parts) == 0 {
		return "no partitions"
	}
	var all []string
	for _, p := range parts {
		all = append(all, fmt.Sprintf("partition %d (%s)", p.Number, describe(p)))
	}
	return strings.Join(all, ", ")
}

// fitsLayout returns an error if the image's store or hash tree is larger than slot A in the
// definitions.
func fitsLayout(l repartdef.Layout, h upgrade.Header) error {
	var verity, data *repartdef.Partition
	for n, d := range l {
		switch _, isVerity, ok := arch.ByStoreType(d.Type); {
		case ok && isVerity && verity == nil:
			verity = &l[n]
		case ok && !isVerity && data == nil:
			data = &l[n]
		}
	}
	for _, part := range []struct {
		what string
		d    *repartdef.Partition
		size int64
	}{{"store", data, h.Store.Size}, {"hash tree", verity, h.Verity.Size}} {
		if part.d.MaxSize > 0 && part.size > part.d.MaxSize {
			return fmt.Errorf("the image's %s of %d bytes does not fit slot A's partition of %d bytes, which %s defines", part.what, part.size, part.d.MaxSize, part.d.File)
		}
	}
	return nil
}

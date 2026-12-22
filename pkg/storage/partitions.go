package storage

import (
	"cmp"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

// Partition is a partition of a disk, with data from sysfs and the udev database.
type Partition struct {
	// Name is the kernel name, such as vda3 or nvme0n1p3.
	Name   string
	Device string
	Number int
	Size   uint64
	// Type, Label and UUID come from the GPT entry. Content is what blkid found, such as ext4.
	Type    string
	Label   string
	UUID    string
	Content string
}

// PartUUIDPath returns udev's link to the partition with this GPT partition UUID.
func PartUUIDPath(uuid string) string {
	return "/dev/disk/by-partuuid/" + uuid
}

// Partitions lists a disk's partitions in partition number order.
func (h Host) Partitions(disk BlockDisk) ([]Partition, error) {
	dir := filepath.Join(h.SysRoot, "block", disk.Name)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var parts []Partition
	for _, e := range entries {
		number, err := readTrimmed(filepath.Join(dir, e.Name(), "partition"))
		if err != nil {
			// Only partitions have this file.
			continue
		}
		n, err := strconv.Atoi(number)
		if err != nil {
			return nil, fmt.Errorf("partition %s: %w", e.Name(), err)
		}
		p, err := h.partition(filepath.Join(dir, e.Name()), e.Name())
		if err != nil {
			return nil, err
		}
		p.Number = n
		parts = append(parts, p)
	}
	slices.SortFunc(parts, func(a, b Partition) int { return cmp.Compare(a.Number, b.Number) })
	return parts, nil
}

// readBlock returns the size in bytes and the udev properties of the block device with the sysfs
// directory dir. sysfs always uses sectors of 512 bytes, whatever the block size.
func (h Host) readBlock(dir string) (uint64, map[string]string, error) {
	devnum, err := readTrimmed(filepath.Join(dir, "dev"))
	if err != nil {
		return 0, nil, err
	}
	sectors, err := readTrimmed(filepath.Join(dir, "size"))
	if err != nil {
		return 0, nil, err
	}
	n, err := strconv.ParseUint(sectors, 10, 64)
	if err != nil {
		return 0, nil, fmt.Errorf("size: %w", err)
	}
	props, err := readUdevProperties(filepath.Join(h.UdevRoot, "b"+devnum))
	return n * 512, props, err
}

func (h Host) partition(dir, name string) (Partition, error) {
	size, props, err := h.readBlock(dir)
	if err != nil {
		return Partition{}, fmt.Errorf("partition %s: %w", name, err)
	}
	return Partition{
		Name:    name,
		Device:  "/dev/" + name,
		Size:    size,
		Type:    strings.ToLower(props["ID_PART_ENTRY_TYPE"]),
		Label:   props["ID_PART_ENTRY_NAME"],
		UUID:    strings.ToLower(props["ID_PART_ENTRY_UUID"]),
		Content: props["ID_FS_TYPE"],
	}, nil
}

// PartitionOf resolves dev, a partition device or a link to one. It returns the name of the
// partition's disk and the partition with its data from sysfs and the udev database. The
// partition's Device is the kernel's device and not the link, which may change. Commands therefore
// act on the partition that was checked.
func (h Host) PartitionOf(dev string) (disk string, p Partition, err error) {
	rel, ok := strings.CutPrefix(dev, "/dev/")
	if !ok {
		return "", Partition{}, fmt.Errorf("%s is not below /dev", dev)
	}
	target, err := filepath.EvalSymlinks(filepath.Join(h.DevRoot, rel))
	if err != nil {
		return "", Partition{}, fmt.Errorf("%s: %w", dev, err)
	}
	name := filepath.Base(target)
	matches, err := filepath.Glob(filepath.Join(h.SysRoot, "block", "*", name, "partition"))
	if err != nil {
		return "", Partition{}, err
	}
	if len(matches) != 1 {
		return "", Partition{}, fmt.Errorf("%s is %s, which is not a partition", dev, "/dev/"+name)
	}
	s, err := readTrimmed(matches[0])
	if err != nil {
		return "", Partition{}, err
	}
	n, err := strconv.Atoi(s)
	if err != nil {
		return "", Partition{}, fmt.Errorf("partition %s: %w", name, err)
	}
	p, err = h.partition(filepath.Dir(matches[0]), name)
	if err != nil {
		return "", Partition{}, err
	}
	p.Number = n
	return filepath.Base(filepath.Dir(filepath.Dir(matches[0]))), p, nil
}

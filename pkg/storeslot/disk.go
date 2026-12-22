// Package storeslot writes an image's store into a store slot of a disk. An upgrade writes the
// inactive slot of the boot disk, and an install writes slot A of the target disk.
//
// A slot has a hash tree partition and a data partition. It is retired before it is written, and
// activated once its store verifies from the disk. A partly written slot therefore never has the
// partition UUIDs that systemd looks for with a UKI's usrhash=.
package storeslot

import (
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/chalkos-dev/chalkos/pkg/arch"
	"github.com/chalkos-dev/chalkos/pkg/imagepart"
	"github.com/chalkos-dev/chalkos/pkg/storage/gpt"
)

// EmptyLabel is the label of a slot without an image, such as slot B after the image's first boot
// creates it.
const EmptyLabel = "_empty"

// Image is the store of an image and its root hash. In the stream from which a slot is written, the
// hash tree follows the store.
type Image struct {
	RootHash      []byte
	Store, Verity imagepart.Part
}

// Slot is a store slot with its verity and data partitions.
type Slot struct {
	Verity, Data gpt.Partition
}

// labelHashDigits is how many hex digits of the root hash are in a slot's labels. A GPT label has
// at most 36 characters, and "store-verity_" takes 13 of them.
const labelHashDigits = 16

// LabelID returns the first 16 hex digits of the root hash, as used in the labels store_<id> and
// store-verity_<id>. Labels are for people and tools. No code finds a store by its label.
func LabelID(rootHash []byte) string {
	return hex.EncodeToString(rootHash)[:labelHashDigits]
}

// Label returns the ID of the store in the slot's labels. It is "" if the slot is retired or empty.
func (s Slot) Label() string {
	id, ok := strings.CutPrefix(s.Data.Name, "store_")
	if !ok || s.Verity.Name != "store-verity_"+id {
		return ""
	}
	return id
}

// Holds reports whether the slot has the partition UUIDs that systemd derives from the root hash. A
// UKI with that hash then boots from this slot.
func (s Slot) Holds(rootHash []byte) bool {
	data, verity := PartitionUUIDs(rootHash)
	return s.Data.UUID == data && s.Verity.UUID == verity
}

// PartitionUUIDs returns the partition UUIDs that systemd looks for with usrhash=. The data
// partition's UUID is the first 128 bits of the root hash, and the verity partition's is the last
// 128 bits.
func PartitionUUIDs(rootHash []byte) (data, verity string) {
	return gpt.FormatUUID(rootHash[:16]), gpt.FormatUUID(rootHash[16:32])
}

// PartitionFile is a partition opened for reading or writing.
type PartitionFile interface {
	io.ReaderAt
	io.WriterAt
	Sync() error
	Close() error
}

// OpenPartition opens a partition's device. For writing it opens the device exclusively. The kernel
// refuses this while the partition is mounted or used by a device-mapper device, as the partitions
// of the running store are. For reading it first drops the partition from the page cache, so that a
// check reads the disk.
func OpenPartition(p gpt.Partition, write bool) (PartitionFile, error) {
	if write {
		return os.OpenFile(p.Node, os.O_RDWR|os.O_EXCL, 0)
	}
	f, err := os.Open(p.Node)
	if err != nil {
		return nil, err
	}
	if err := unix.Fadvise(int(f.Fd()), 0, 0, unix.FADV_DONTNEED); err != nil {
		f.Close()
		return nil, fmt.Errorf("drop the cached data of %s: %w", p.Node, err)
	}
	return f, nil
}

// StoreSlots returns the two store slots of a disk, slot A first. It pairs the verity and data
// partitions in disk order. disk is used only in errors.
func StoreSlots(disk string, parts []gpt.Partition) ([]Slot, error) {
	var verity, data []gpt.Partition
	for _, p := range parts {
		switch _, isVerity, ok := arch.ByStoreType(p.Type); {
		case ok && isVerity:
			verity = append(verity, p)
		case ok:
			data = append(data, p)
		}
	}
	if len(verity) != 2 || len(data) != 2 {
		return nil, fmt.Errorf("%s has %d store and %d verity partitions; it needs two slots of each", disk, len(data), len(verity))
	}
	return []Slot{{verity[0], data[0]}, {verity[1], data[1]}}, nil
}

// Fits returns an error if the image's store or hash tree is larger than its partition in the slot.
func (s Slot) Fits(h Image) error {
	if h.Store.Size > s.Data.Bytes() || h.Verity.Size > s.Verity.Bytes() {
		return fmt.Errorf("the image's store of %d bytes and hash tree of %d bytes do not fit the slot's partitions of %d and %d bytes", h.Store.Size, h.Verity.Size, s.Data.Bytes(), s.Verity.Bytes())
	}
	return nil
}

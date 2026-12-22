package storage

import (
	"crypto/sha256"
	"encoding/hex"
)

// UUIDOf returns a hash of input in the form of a UUID. The same input must always give the same
// UUID, because the image derives the partition types in the same way and installed nodes have
// recorded the seeds of their disks.
func UUIDOf(input string) string {
	sum := sha256.Sum256([]byte(input))
	h := hex.EncodeToString(sum[:16])
	return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:32]
}

// PartitionType returns the GPT type of the chalkos partition with this label. The type is a hash
// of the label, so that repart never confuses two partitions. The repart definitions of the image
// and of the node use the same types.
func PartitionType(label string) string { return UUIDOf("chalkos-partition-type:" + label) }

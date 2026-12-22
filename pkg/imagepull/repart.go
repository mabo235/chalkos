package imagepull

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"strings"

	"github.com/chalkos-dev/chalkos/pkg/storage/gpt"
)

// repartSeed is the seed for systemd-repart in an image's build, the default of NixOS's
// image.repart.seed. repart derives the disk's GUID, the ESP's partition UUID and the volume ID of
// its file system from the seed. They are therefore the same in every build, and a pull gives its
// raw disk image the same ones.
const repartSeed = "0867da16-f251-457d-a9e8-c31f9a3c220b"

// deriveUUID derives a UUID from base and token like systemd-repart. It is the first half of the
// HMAC-SHA256 of token with base's bytes as the key, marked as a version 4 UUID.
func deriveUUID(base string, token []byte) string {
	key, _ := hex.DecodeString(strings.ReplaceAll(base, "-", ""))
	m := hmac.New(sha256.New, key)
	m.Write(token)
	id := m.Sum(nil)[:16]
	id[6] = id[6]&0x0f | 0x40
	id[8] = id[8]&0x3f | 0x80
	return gpt.FormatUUID(id)
}

// diskUUID returns the disk GUID that systemd-repart gives an image's raw disk image.
func diskUUID() string { return deriveUUID(repartSeed, []byte("disk-uuid")) }

// espUUID returns the partition UUID that systemd-repart gives the ESP. The key is the seed.
// Because the ESP is the first partition of its type, the token is only the type's bytes.
func espUUID() string {
	typ, _ := hex.DecodeString(strings.ReplaceAll(gpt.TypeESP, "-", ""))
	return deriveUUID(repartSeed, typ)
}

// espVolumeID returns the volume ID of the ESP's file system. systemd-repart passes it to mkfs.fat.
// It is the first 32 bits of the file system UUID, which is derived from the partition UUID.
func espVolumeID(partUUID string) uint32 {
	fs, _ := hex.DecodeString(strings.ReplaceAll(deriveUUID(partUUID, []byte("file-system-uuid")), "-", ""))
	return binary.BigEndian.Uint32(fs)
}

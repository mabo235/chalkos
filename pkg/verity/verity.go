// Package verity reads and checks dm-verity hash trees in the format of systemd-repart and
// veritysetup. The superblock comes first, then the levels of the tree from the top down. A store's
// root hash covers the data blocks counted in the superblock. The data partition may be larger.
package verity

import (
	"bytes"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math/bits"
)

// SuperblockSize is the size of the superblock at the start of a hash device.
const SuperblockSize = 512

var signature = []byte("verity\x00\x00")

// Superblock describes a hash tree. It supports only what systemd-repart writes: version 1, hash
// type 1 (the salt before the block) and SHA-256.
type Superblock struct {
	UUID          [16]byte
	DataBlockSize uint32
	HashBlockSize uint32
	DataBlocks    uint64
	Salt          []byte
}

// ParseSuperblock reads the superblock at the start of a hash device.
func ParseSuperblock(b []byte) (Superblock, error) {
	if len(b) < SuperblockSize {
		return Superblock{}, errors.New("no verity superblock: too short")
	}
	if !bytes.Equal(b[:8], signature) {
		return Superblock{}, errors.New("no verity superblock")
	}
	le := binary.LittleEndian
	if v := le.Uint32(b[8:]); v != 1 {
		return Superblock{}, fmt.Errorf("verity superblock version %d is not supported", v)
	}
	if t := le.Uint32(b[12:]); t != 1 {
		return Superblock{}, fmt.Errorf("verity hash type %d is not supported", t)
	}
	if alg := string(bytes.TrimRight(b[32:64], "\x00")); alg != "sha256" {
		return Superblock{}, fmt.Errorf("verity hash algorithm %q is not supported", alg)
	}
	sb := Superblock{
		DataBlockSize: le.Uint32(b[64:]),
		HashBlockSize: le.Uint32(b[68:]),
		DataBlocks:    le.Uint64(b[72:]),
	}
	copy(sb.UUID[:], b[16:32])
	saltSize := int(le.Uint16(b[80:]))
	if saltSize > 256 {
		return Superblock{}, fmt.Errorf("verity salt of %d bytes is too long", saltSize)
	}
	sb.Salt = bytes.Clone(b[88 : 88+saltSize])
	return sb, sb.validate()
}

// maxBlockSize is the largest block size that the kernel's dm-verity supports. A block must not be
// larger than a page.
const maxBlockSize = 4096

func (sb Superblock) validate() error {
	for _, size := range []uint32{sb.DataBlockSize, sb.HashBlockSize} {
		if size < 512 || size > maxBlockSize || size&(size-1) != 0 {
			return fmt.Errorf("verity block size %d is not a power of two from 512 to %d", size, maxBlockSize)
		}
	}
	if sb.DataBlocks == 0 || sb.DataBlocks > 1<<40 {
		return fmt.Errorf("verity tree of %d data blocks", sb.DataBlocks)
	}
	return nil
}

// Marshal encodes the superblock as it is stored at the start of a hash device.
func (sb Superblock) Marshal() []byte {
	b := make([]byte, SuperblockSize)
	le := binary.LittleEndian
	copy(b, signature)
	le.PutUint32(b[8:], 1)
	le.PutUint32(b[12:], 1)
	copy(b[16:], sb.UUID[:])
	copy(b[32:], "sha256")
	le.PutUint32(b[64:], sb.DataBlockSize)
	le.PutUint32(b[68:], sb.HashBlockSize)
	le.PutUint64(b[72:], sb.DataBlocks)
	le.PutUint16(b[80:], uint16(len(sb.Salt)))
	copy(b[88:], sb.Salt)
	return b
}

// DataSize returns how many bytes of the data device the tree covers.
func (sb Superblock) DataSize() int64 { return int64(sb.DataBlocks) * int64(sb.DataBlockSize) }

// HashSize returns how many bytes of the hash device the superblock and the tree take.
func (sb Superblock) HashSize() int64 {
	levels := sb.levels()
	end := sb.hashStart()
	for _, l := range levels {
		end += l.blocks
	}
	return end * int64(sb.HashBlockSize)
}

// level is one level of the tree. start is its position on the hash device and blocks its length,
// both in hash blocks. Level 0 has the digests of the data blocks.
type level struct{ start, blocks int64 }

// hashStart returns the number of the first hash block after the superblock.
func (sb Superblock) hashStart() int64 {
	hbs := int64(sb.HashBlockSize)
	return (SuperblockSize + hbs - 1) / hbs
}

// perBlockBits returns log2 of the number of digests in a hash block.
func (sb Superblock) perBlockBits() int {
	return bits.Len32(sb.HashBlockSize/sha256.Size) - 1
}

// levels returns the levels of the tree with the same layout as veritysetup. There are enough
// levels that the top one has a single block. The top level comes first on the device.
func (sb Superblock) levels() []level {
	b := sb.perBlockBits()
	n := 0
	for b*n < 64 && (sb.DataBlocks-1)>>(b*n) != 0 {
		n++
	}
	levels := make([]level, n)
	pos := sb.hashStart()
	for i := n - 1; i >= 0; i-- {
		shift := uint((i + 1) * b)
		levels[i] = level{start: pos, blocks: int64((sb.DataBlocks + 1<<shift - 1) >> shift)}
		pos += levels[i].blocks
	}
	return levels
}

func (sb Superblock) digest(block []byte) [sha256.Size]byte {
	h := sha256.New()
	h.Write(sb.Salt)
	h.Write(block)
	var d [sha256.Size]byte
	h.Sum(d[:0])
	return d
}

// readChunk is how many bytes are read from a device at a time while hashing it.
const readChunk = 4 << 20

// hashLevel hashes n blocks of size bs that start at offset off in src. It calls emit with each
// finished hash block of the next level, in order.
func (sb Superblock) hashLevel(src io.ReaderAt, off, n int64, bs int, emit func(j int64, block []byte) error) error {
	perBlock := int64(1) << sb.perBlockBits()
	hashBlock := make([]byte, sb.HashBlockSize)
	groups := max(readChunk/(int64(bs)*perBlock), 1)
	// A level smaller than readChunk needs only a buffer of its own size.
	buf := make([]byte, min(n, groups*perBlock)*int64(bs))
	for first := int64(0); first < n; first += groups * perBlock {
		count := min(groups*perBlock, n-first)
		chunk := buf[:count*int64(bs)]
		if _, err := src.ReadAt(chunk, off+first*int64(bs)); err != nil {
			return fmt.Errorf("read block %d: %w", first, err)
		}
		for g := int64(0); g*perBlock < count; g++ {
			clear(hashBlock)
			for k := int64(0); k < perBlock && g*perBlock+k < count; k++ {
				i := (g*perBlock + k) * int64(bs)
				d := sb.digest(chunk[i : i+int64(bs)])
				copy(hashBlock[k*sha256.Size:], d[:])
			}
			if err := emit((first/perBlock)+g, hashBlock); err != nil {
				return err
			}
		}
	}
	return nil
}

// Tree computes the hash device for the data. It returns the content of the device, which is the
// superblock and the tree, and the root hash.
func Tree(data io.ReaderAt, sb Superblock) ([]byte, []byte, error) {
	if err := sb.validate(); err != nil {
		return nil, nil, err
	}
	dev := make([]byte, sb.HashSize())
	copy(dev, sb.Marshal())
	root, err := sb.walk(data, bytes.NewReader(dev), func(l level, j int64, block []byte) error {
		copy(dev[(l.start+j)*int64(sb.HashBlockSize):], block)
		return nil
	})
	return dev, root, err
}

// Verify checks the data and hash devices against the root hash. It checks every data block that
// the tree covers and every block of the tree. It returns the superblock of the hash device.
func Verify(data, hash io.ReaderAt, root []byte) (Superblock, error) {
	sb, err := readSuperblock(hash)
	if err != nil {
		return Superblock{}, err
	}
	stored := make([]byte, sb.HashBlockSize)
	got, err := sb.walk(data, hash, func(l level, j int64, block []byte) error {
		if _, err := hash.ReadAt(stored, (l.start+j)*int64(sb.HashBlockSize)); err != nil {
			return fmt.Errorf("read hash block %d: %w", l.start+j, err)
		}
		if !bytes.Equal(stored, block) {
			return fmt.Errorf("hash block %d does not match the blocks it covers", l.start+j)
		}
		return nil
	})
	if err != nil {
		return Superblock{}, err
	}
	if len(root) != len(got) || subtle.ConstantTimeCompare(root, got) != 1 {
		return Superblock{}, fmt.Errorf("the verity root hash is %x, want %x", got, root)
	}
	return sb, nil
}

// walk computes the tree level by level, calls emit with each hash block and returns the root hash.
// It computes each level above the first from the level below, which it reads from tree. emit has
// checked or written that level by then.
func (sb Superblock) walk(data, tree io.ReaderAt, emit func(l level, j int64, block []byte) error) ([]byte, error) {
	levels := sb.levels()
	if len(levels) == 0 {
		block := make([]byte, sb.DataBlockSize)
		if _, err := data.ReadAt(block, 0); err != nil {
			return nil, fmt.Errorf("read data block 0: %w", err)
		}
		d := sb.digest(block)
		return d[:], nil
	}
	if err := sb.hashLevel(data, 0, int64(sb.DataBlocks), int(sb.DataBlockSize), func(j int64, block []byte) error {
		return emit(levels[0], j, block)
	}); err != nil {
		return nil, fmt.Errorf("data: %w", err)
	}
	hbs := int64(sb.HashBlockSize)
	for i := 1; i < len(levels); i++ {
		below := levels[i-1]
		if err := sb.hashLevel(tree, below.start*hbs, below.blocks, int(hbs), func(j int64, block []byte) error {
			return emit(levels[i], j, block)
		}); err != nil {
			return nil, fmt.Errorf("hash level %d: %w", i, err)
		}
	}
	return sb.topDigest(tree, levels)
}

// topDigest reads the top hash block of the tree, the last of levels, and returns its digest, which
// is the root hash.
func (sb Superblock) topDigest(tree io.ReaderAt, levels []level) ([]byte, error) {
	top := make([]byte, sb.HashBlockSize)
	if _, err := tree.ReadAt(top, levels[len(levels)-1].start*int64(sb.HashBlockSize)); err != nil {
		return nil, fmt.Errorf("read the top hash block: %w", err)
	}
	d := sb.digest(top)
	return d[:], nil
}

// readSuperblock reads and parses the superblock at the start of a hash device.
func readSuperblock(hash io.ReaderAt) (Superblock, error) {
	head := make([]byte, SuperblockSize)
	if _, err := hash.ReadAt(head, 0); err != nil {
		return Superblock{}, fmt.Errorf("read the verity superblock: %w", err)
	}
	return ParseSuperblock(head)
}

// Root reads the hash device's superblock and computes the root hash from the top hash block. It
// does not check the blocks below. This is a quick way to see which tree the device has, before
// Verify checks it.
func Root(hash io.ReaderAt) (Superblock, []byte, error) {
	sb, err := readSuperblock(hash)
	if err != nil {
		return Superblock{}, nil, err
	}
	levels := sb.levels()
	if len(levels) == 0 {
		return sb, nil, errors.New("a tree of one data block has no hash block")
	}
	root, err := sb.topDigest(hash, levels)
	if err != nil {
		return Superblock{}, nil, err
	}
	return sb, root, nil
}

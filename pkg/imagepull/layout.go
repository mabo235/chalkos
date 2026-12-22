package imagepull

import (
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/google/go-containerregistry/pkg/v1/types"

	"github.com/chalkos-dev/chalkos/pkg/ociimage"
	"github.com/chalkos-dev/chalkos/pkg/verity"
)

// checkDiskLayout checks the store in a layout of the disk format against its hash tree, block by
// block like dm-verity.
func checkDiskLayout(tmp string, a *ociimage.Artifact) error {
	blob := func(mediaType types.MediaType) (*os.File, int64, error) {
		d, err := a.Descriptor(mediaType)
		if err != nil {
			return nil, 0, err
		}
		f, err := os.Open(filepath.Join(tmp, "blobs", d.Digest.Algorithm, d.Digest.Hex))
		return f, d.Size, err
	}
	store, storeSize, err := blob(ociimage.StoreType)
	if err != nil {
		return err
	}
	defer store.Close()
	tree, treeSize, err := blob(ociimage.HashTreeType)
	if err != nil {
		return err
	}
	defer tree.Close()
	return checkStore(store, tree, storeSize, treeSize, a.Header.RootHash)
}

// checkStore checks the size bytes of the store in data against the treeSize bytes of the hash tree
// in tree and the root hash, given in hex. It checks every block like dm-verity. The tree must
// cover exactly the store, as it does in an image's build.
func checkStore(data, tree io.ReaderAt, size, treeSize int64, rootHash string) error {
	root, err := hex.DecodeString(rootHash)
	if err != nil {
		return err
	}
	sb, err := verity.Verify(data, tree, root)
	if err != nil {
		return fmt.Errorf("its store does not match its hash tree: %w", err)
	}
	if sb.DataSize() != size || sb.HashSize() != treeSize {
		return fmt.Errorf("its hash tree of %d bytes covers %d bytes of store, but its hash tree layer is %d bytes and its store layer %d", sb.HashSize(), sb.DataSize(), treeSize, size)
	}
	return nil
}

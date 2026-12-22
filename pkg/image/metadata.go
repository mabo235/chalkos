package image

import (
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/chalkos-dev/chalkos/pkg/schema"
)

// Provenance returns the revision and tag from the metadata.json in dir, if that describes the
// image with the root hash. A raw image may be next to the metadata of another image, for example
// if it was copied into the directory of an older build. If the metadata has another root hash or
// cannot be read, Provenance returns empty values and an error that says why. For an image without
// metadata, such as one built by hand, it returns empty values and no error.
func Provenance(dir string, rootHash []byte) (revision, tag string, err error) {
	data, err := os.ReadFile(filepath.Join(dir, "metadata.json"))
	if errors.Is(err, os.ErrNotExist) {
		return "", "", nil
	}
	if err != nil {
		return "", "", err
	}
	md, err := schema.ParseMetadata(data)
	if err != nil {
		return "", "", err
	}
	if !strings.EqualFold(md.RootHash, hex.EncodeToString(rootHash)) {
		return "", "", fmt.Errorf("it names the root hash %q, not the image's", md.RootHash)
	}
	return md.Revision, md.Tag, nil
}

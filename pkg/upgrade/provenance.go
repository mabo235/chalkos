package upgrade

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"io/fs"
	"log"
	"os"
)

// ImagesRecord is the path of the provenance record on STATE, relative to its mount point.
const ImagesRecord = "chalkd/images.json"

// Provenance is the git revision and tag of the flake an image was built from. It is only shown
// next to an image's root hash; nothing is decided by it. Two builds of one revision may differ,
// and different revisions may give the same store.
type Provenance struct {
	Revision string `json:"revision,omitempty"`
	Tag      string `json:"tag,omitempty"`
}

// Images is the provenance record. It maps the root hash of each image's store, in hex, to the
// image's provenance.
type Images map[string]Provenance

// ReadImages reads the provenance record at path. It returns an empty record if the file is missing
// or cannot be read, because the record is only used for display.
func ReadImages(path string) Images {
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return Images{}
	}
	var images Images
	if err == nil {
		err = json.Unmarshal(data, &images)
	}
	if err != nil || images == nil {
		log.Printf("read the record of the images' provenance, %s: %v", path, err)
		return Images{}
	}
	return images
}

// Of returns the provenance of the image whose store has the given root hash. It is empty if the
// record does not contain the image.
func (im Images) Of(rootHash []byte) Provenance {
	return im[hex.EncodeToString(rootHash)]
}

// Keep removes every image from the record except those with a root hash in keep. These are the
// stores that the UKIs on the ESP boot.
func (im Images) Keep(keep [][]byte) Images {
	out := Images{}
	for _, k := range keep {
		if old, ok := im[hex.EncodeToString(k)]; ok {
			out[hex.EncodeToString(k)] = old
		}
	}
	return out
}

// Record adds the image's provenance to the record and removes other images like Keep does. If the
// build has no revision or tag, the record keeps what it had for this store.
func (im Images) Record(rootHash []byte, p Provenance, keep [][]byte) Images {
	out := im.Keep(keep)
	id := hex.EncodeToString(rootHash)
	if old, ok := im[id]; ok {
		out[id] = old
	}
	if p != (Provenance{}) {
		out[id] = p
	}
	return out
}

// Encode returns the record in the format of images.json.
func (im Images) Encode() ([]byte, error) {
	data, err := json.MarshalIndent(im, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(data, '\n'), nil
}

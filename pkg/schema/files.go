package schema

import (
	"fmt"
	"path/filepath"
	"strings"
)

// LoadFiles compiles schemas given by file name, for example from a request with the schemas/ of an
// image directory. A name must be a plain .json file name without a directory. Errors use these
// names.
func LoadFiles(files map[string][]byte) (*Schemas, error) {
	for name := range files {
		if name != filepath.Base(name) || strings.HasPrefix(name, ".") || !strings.HasSuffix(name, ".json") {
			return nil, fmt.Errorf("%q is not the name of a schema file", name)
		}
	}
	return compile(files, "")
}

// Package flavor reads the name of an image's flavor. The flavor's module writes it to File. A
// plain image does not have this file.
package flavor

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strings"
)

// File contains the name of the image's flavor and a line break.
const File = "/etc/chalkos/flavor"

// None is the flavor of a plain image.
const None = ""

// Read returns the flavor in the file at path, or None if the file is missing.
func Read(path string) (string, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return None, nil
	}
	if err != nil {
		return "", err
	}
	name := strings.TrimSuffix(string(data), "\n")
	if name == "" || strings.ContainsAny(name, "\n/ ") {
		return "", fmt.Errorf("%s names no flavor: %q", path, data)
	}
	return name, nil
}

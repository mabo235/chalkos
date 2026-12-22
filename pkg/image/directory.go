package image

import (
	"fmt"
	"os"
	"path/filepath"
)

// FindRaw returns the path of the only raw image in the image directory dir. If dir is a file, it
// returns dir.
func FindRaw(dir string) (string, error) {
	if info, err := os.Stat(dir); err != nil || !info.IsDir() {
		return dir, err
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return "", err
	}
	var raws []string
	for _, e := range entries {
		if !e.IsDir() && filepath.Ext(e.Name()) == ".raw" {
			raws = append(raws, e.Name())
		}
	}
	if len(raws) != 1 {
		return "", fmt.Errorf("want exactly one .raw image in %s, found %v", dir, raws)
	}
	return filepath.Join(dir, raws[0]), nil
}

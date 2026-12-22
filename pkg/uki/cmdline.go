package uki

import (
	"fmt"
	"os"
)

// RunningHash returns the verity root hash of the store that the running kernel booted. It is
// usrhash= on the kernel command line, which is read from path. On a node this is /proc/cmdline.
func RunningHash(path string) ([]byte, error) {
	cmdline, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read the kernel command line: %w", err)
	}
	hash, err := UsrHash(string(cmdline))
	if err != nil {
		return nil, fmt.Errorf("the running store: %w", err)
	}
	return hash, nil
}

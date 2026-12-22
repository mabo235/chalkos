// Command bootmedia verifies a raw image with the reader that chalkctl uses for an install. It also
// verifies every data block against the hash tree, without mounting the disk.
package main

import (
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"

	"github.com/chalkos-dev/chalkos/pkg/image"
	"github.com/chalkos-dev/chalkos/pkg/schema"
	"github.com/chalkos-dev/chalkos/pkg/verity"
)

func main() {
	if len(os.Args) != 4 {
		fmt.Fprintln(os.Stderr, "usage: bootmedia DIRECTORY ARCHITECTURE PLATFORM")
		os.Exit(2)
	}
	if err := check(os.Args[1], os.Args[2], os.Args[3]); err != nil {
		fmt.Fprintln(os.Stderr, os.Args[1], err)
		os.Exit(1)
	}
}

func check(dir, architecture, platform string) error {
	raw, err := image.FindRaw(dir)
	if err != nil {
		return err
	}
	partitions, err := image.ReadPartitions(filepath.Join(dir, "repart-output.json"))
	if err != nil {
		return err
	}
	p, err := image.OpenParts(raw, partitions, true)
	if err != nil {
		return err
	}
	defer p.Close()
	if p.Architecture != architecture || p.Info.Platform() != platform {
		return fmt.Errorf("got architecture %q, platform %q, want %q, %q", p.Architecture, p.Info.Platform(), architecture, platform)
	}
	md, err := schema.ReadMetadata(dir)
	if err != nil {
		return err
	}
	if md.ID != p.Info.ID() || md.Name != p.Info.Name() || md.Platform != platform || md.RootHash != hex.EncodeToString(p.Store.RootHash) {
		return fmt.Errorf("metadata.json disagrees with the UKI or its store")
	}
	if _, err := verity.Verify(p.Store.Data, p.Store.HashTree, p.Store.RootHash); err != nil {
		return fmt.Errorf("verify store: %w", err)
	}
	fmt.Printf("verified %s (%s, %s), root hash %s\n", raw, p.Architecture, filepath.Base(p.BootLoader), md.RootHash)
	return nil
}

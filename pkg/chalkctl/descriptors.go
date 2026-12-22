package chalkctl

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/chalkos-dev/chalkos/pkg/arch"
	"github.com/chalkos-dev/chalkos/pkg/atomicfile"
	"github.com/chalkos-dev/chalkos/pkg/fleet"
	"github.com/chalkos-dev/chalkos/pkg/hook"
	"github.com/chalkos-dev/chalkos/pkg/orchestration"
	"github.com/chalkos-dev/chalkos/pkg/sdk"
)

// descriptorCache keeps the descriptors chalkctl has read, by digest. Help and completion can then
// list a fleet's flavor commands without reading its images again, even offline or when a registry
// is down.
//
// Each descriptor has a directory with its orchestration.json and hooks.json. images/ maps an image
// to the digest of its descriptor. If dir is empty, nothing is cached.
type descriptorCache struct{ dir string }

// descriptorCache returns the cache in chalkos/descriptors under $XDG_CACHE_HOME or ~/.cache.
func (a *app) descriptorCache() descriptorCache {
	if a.cacheHome == "" {
		return descriptorCache{}
	}
	return descriptorCache{dir: filepath.Join(a.cacheHome, "chalkos", "descriptors")}
}

// digestDir returns the directory for a descriptor's digest, named sha256-<hex>.
func (c descriptorCache) digestDir(digest string) string {
	return filepath.Join(c.dir, strings.ReplaceAll(digest, ":", "-"))
}

// put stores a descriptor's files under its digest, unless they are already there.
func (c descriptorCache) put(digest string, orch, hooks []byte) error {
	if c.dir == "" || digest == "" {
		return nil
	}
	if _, ok := c.get(digest); ok {
		return nil
	}
	dir := c.digestDir(digest)
	if err := atomicfile.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	for name, data := range map[string][]byte{orchestration.File: orch, hook.TableFile: hooks} {
		if err := atomicfile.WriteFile(filepath.Join(dir, name), data, 0o644); err != nil {
			return err
		}
	}
	return nil
}

// get returns the descriptor with the digest. It returns false if the descriptor is not cached or
// its files do not match the digest.
func (c descriptorCache) get(digest string) (*orchestration.Bundle, bool) {
	if c.dir == "" || digest == "" {
		return nil, false
	}
	dir := c.digestDir(digest)
	orch, err := readOptional(filepath.Join(dir, orchestration.File))
	if err != nil {
		return nil, false
	}
	hooks, err := readOptional(filepath.Join(dir, hook.TableFile))
	if err != nil || orchestration.Digest(orch, hooks) != digest {
		return nil, false
	}
	b, err := orchestration.Load(orch, hooks)
	return b, err == nil && b != nil
}

// putImage records the digest of an image's descriptor. key comes from imageKey.
func (c descriptorCache) putImage(key, digest string) error {
	if c.dir == "" || digest == "" {
		return nil
	}
	if old, ok := c.image(key); ok && old == digest {
		return nil
	}
	if err := atomicfile.MkdirAll(filepath.Join(c.dir, "images"), 0o755); err != nil {
		return err
	}
	return atomicfile.WriteFile(filepath.Join(c.dir, "images", key), []byte(digest+"\n"), 0o644)
}

// image returns the descriptor digest that putImage recorded for key.
func (c descriptorCache) image(key string) (string, bool) {
	if c.dir == "" {
		return "", false
	}
	data, err := os.ReadFile(filepath.Join(c.dir, "images", key))
	if err != nil {
		return "", false
	}
	digest := strings.TrimSpace(string(data))
	return digest, digest != ""
}

// remember caches the descriptor in the contract of the image src, or records that the image has
// none.
func (c descriptorCache) remember(src fleet.ImageSource, architecture string, ct sdk.Contract) {
	if ct.DescriptorDigest == "" {
		_ = c.putImage(imageKey(src, architecture), noDescriptor)
		return
	}
	// Errors are ignored, because the cache only saves reading images again.
	if c.put(ct.DescriptorDigest, ct.Orchestration, ct.Hooks) == nil {
		_ = c.putImage(imageKey(src, architecture), ct.DescriptorDigest)
	}
}

// imageKey returns the file name for the image src in the cache's images/. An OCI reference with a
// pinned digest gives sha256-<hex>. Other references and directories give ref- or dir- followed by
// their SHA-256.
//
// The images of an index have different descriptors, so the key of an OCI reference ends with the
// architecture unless it is the default.
func imageKey(src fleet.ImageSource, architecture string) string {
	if src.OCI != "" {
		key := "ref-" + hexSum(src.OCI)
		if _, digest, ok := strings.Cut(src.OCI, "@sha256:"); ok {
			key = "sha256-" + digest
		}
		if architecture != arch.Default {
			key += "-" + architecture
		}
		return key
	}
	return "dir-" + hexSum(src.Directory)
}

// hexSum returns the SHA-256 of s in hex.
func hexSum(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}

// readOptional reads a file and returns nil if it does not exist.
func readOptional(path string) ([]byte, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	return data, err
}

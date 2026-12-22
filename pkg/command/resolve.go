package command

import (
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
)

// maxLinks limits how many symbolic links are followed for one path, like the kernel's limit.
const maxLinks = 40

// Resolve returns where a file of the image rooted at root is on this node. name is its absolute
// path in the image. Symbolic links are resolved within the image, so a link from /etc into
// /nix/store leads to the image's store. If there is no such file, the error wraps fs.ErrNotExist.
func Resolve(root, name string) (string, error) {
	return resolve(name, func(p string) (string, error) { return filepath.Join(root, filepath.FromSlash(p)), nil })
}

// ResolveInStore returns where a file of an image is on this node, if only the image's store is
// available, at store. name is the file's path in the image. Symbolic links are followed within the
// store. For a link out of the store, the error wraps fs.ErrNotExist.
func ResolveInStore(store, name string) (string, error) {
	return resolve(name, func(p string) (string, error) {
		switch p {
		case "/", "/nix", "/nix/store":
			return store, nil
		}
		if rest, ok := strings.CutPrefix(p, "/nix/store/"); ok {
			return filepath.Join(store, filepath.FromSlash(rest)), nil
		}
		return "", fmt.Errorf("%s is outside the image's store: %w", p, fs.ErrNotExist)
	})
}

// resolve follows the symbolic links in name, a path in an image, and returns where the file is on
// this node. host maps a path in the image to its place on the node.
func resolve(name string, host func(string) (string, error)) (string, error) {
	if !path.IsAbs(name) {
		return "", fmt.Errorf("%s is not an absolute path of the image", name)
	}
	logical, rest := "/", strings.Split(path.Clean(name), "/")[1:]
	for links := 0; len(rest) > 0; {
		next := path.Join(logical, rest[0])
		rest = rest[1:]
		p, err := host(next)
		if err != nil {
			return "", fmt.Errorf("%s in the image: %w", name, err)
		}
		info, err := os.Lstat(p)
		if err != nil {
			return "", fmt.Errorf("%s in the image: %w", name, err)
		}
		if info.Mode()&fs.ModeSymlink == 0 {
			logical = next
			continue
		}
		if links++; links > maxLinks {
			return "", fmt.Errorf("%s in the image: too many symbolic links", name)
		}
		target, err := os.Readlink(p)
		if err != nil {
			return "", err
		}
		if !path.IsAbs(target) {
			target = path.Join(logical, target)
		}
		rest = append(strings.Split(path.Clean(target), "/")[1:], rest...)
		logical = "/"
	}
	return host(logical)
}

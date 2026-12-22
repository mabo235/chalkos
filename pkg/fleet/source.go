package fleet

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/chalkos-dev/chalkos/pkg/config"
)

// fileSource reads the config files listed in files from the file system. Paths are relative to the
// file that contains them. Messages show paths relative to dir if they are below it. Its methods do
// not change it, so nodes can be built concurrently.
type fileSource struct {
	dir string
}

// Resolve resolves a path or glob against the directory of the file from. The directory is escaped
// first, so that glob characters in its name, such as in lab[1], are taken literally. An absolute
// glob is returned as written.
func (f fileSource) Resolve(from, pattern string) string {
	return absolute(escapeGlob(filepath.Dir(from)), pattern)
}

// Expand returns the files that paths and globs match. A glob skips directories; a path to a
// directory is refused.
func (f fileSource) Expand(patterns []string) ([]string, error) {
	var files []string
	seen := map[string]bool{}
	for _, p := range patterns {
		matches, err := filepath.Glob(p)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", rel(f.dir, p), err)
		}
		var named, dirs []string
		for _, m := range matches {
			// A glob also matches a dangling link.
			info, err := os.Stat(m)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", rel(f.dir, p), err)
			}
			if info.IsDir() {
				dirs = append(dirs, m)
				continue
			}
			named = append(named, m)
		}
		if len(named) == 0 {
			if len(dirs) > 0 {
				return nil, fmt.Errorf("%s names only the directory %s; name its files, such as %s", rel(f.dir, p), rel(f.dir, dirs[0]), filepath.Join(rel(f.dir, dirs[0]), "*.yaml"))
			}
			return nil, fmt.Errorf("%s names no file", rel(f.dir, p))
		}
		for _, n := range named {
			if !seen[n] {
				seen[n] = true
				files = append(files, n)
			}
		}
	}
	return files, nil
}

// Read parses the config file name. It refuses a file with a guard, because that is a cluster file.
func (f fileSource) Read(name string) ([]config.Document, error) {
	data, err := os.ReadFile(name)
	if err != nil {
		return nil, err
	}
	if startsWithGuard(data) {
		return nil, fmt.Errorf("%s starts with %s, which marks cluster files; files names config files", rel(f.dir, name), guardDirective)
	}
	docs, err := config.Parse(bytes.NewReader(data))
	if err != nil {
		return nil, fmt.Errorf("%s: %w", rel(f.dir, name), err)
	}
	return docs, nil
}

// rel returns a path or glob for messages, relative to dir if it is below it.
func rel(dir, p string) string {
	for _, d := range []string{dir, escapeGlob(dir)} {
		if r, err := filepath.Rel(d, p); err == nil && !strings.HasPrefix(r, "..") {
			return r
		}
	}
	return p
}

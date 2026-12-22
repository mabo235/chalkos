package outputs

import (
	"errors"
	"fmt"
	"io/fs"
	"log"
	"maps"
	"os"
	"path/filepath"
	"slices"
)

// Staged has rendered and checked outputs that wait below Root/.staging to be swapped in.
type Staged struct {
	root    string
	defs    map[string]Definition
	staging map[string]string
	states  map[string]State
}

// States returns the states of the staged outputs by name.
func (s *Staged) States() map[string]State {
	return maps.Clone(s.states)
}

// Dirs returns the directories with the files of the staged outputs, by name. They are valid until
// Swap or Discard.
func (s *Staged) Dirs() map[string]string {
	return maps.Clone(s.staging)
}

// Swap makes the dir of each staged output link to the new files. It replaces the link with one
// rename, so a service reads either the old or the new files and never a mix. It then removes the
// old files and records the hash of each swapped output in the status.
//
// Unless the definition sets Replace, an output fails if its dir is anything but an empty directory
// or a link to an earlier render. The dir then stays unchanged.
func (s *Staged) Swap() error {
	if len(s.staging) == 0 {
		return nil
	}
	rendered := filepath.Join(s.root, ".rendered")
	if err := os.MkdirAll(rendered, 0o755); err != nil {
		return err
	}
	var errs []error
	swapped := map[string]State{}
	for _, name := range slices.Sorted(maps.Keys(s.staging)) {
		if err := s.swap(name, rendered); err != nil {
			errs = append(errs, fmt.Errorf("output %s: swap in the rendered files: %w", name, err))
			continue
		}
		swapped[name] = s.states[name]
	}
	if err := updateStatus(s.root, func(st map[string]Status) {
		for name, state := range swapped {
			st[name] = Status{Hash: state.Files}
		}
	}); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

func (s *Staged) swap(name, rendered string) error {
	def := s.defs[name]
	dir := def.Dir
	info, err := os.Lstat(dir)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	exists := err == nil
	old, _ := os.Readlink(dir)
	if exists && !def.Replace && !replaceable(dir, info, old, rendered) {
		return fmt.Errorf("%s holds another program's files; a swap replaces only an empty directory or a link to an earlier render", dir)
	}
	target := filepath.Join(rendered, filepath.Base(s.staging[name]))
	if err := os.Rename(s.staging[name], target); err != nil {
		return err
	}
	delete(s.staging, name)
	if err := os.MkdirAll(filepath.Dir(dir), 0o755); err != nil {
		return err
	}
	if exists && info.IsDir() {
		// A rename cannot replace a directory made by an earlier image or a tmpfiles rule.
		if err := os.RemoveAll(dir); err != nil {
			return err
		}
	}
	link := filepath.Join(filepath.Dir(dir), "."+filepath.Base(dir)+".link")
	os.Remove(link)
	if err := os.Symlink(target, link); err != nil {
		return err
	}
	if err := os.Rename(link, dir); err != nil {
		os.Remove(link)
		return err
	}
	if old != "" && old != target && filepath.Dir(old) == rendered {
		if err := os.RemoveAll(old); err != nil {
			log.Printf("output %s: remove the files it replaced: %v", name, err)
		}
	}
	return nil
}

// ClearFailures removes the recorded failures of the staged outputs, because these passed. It is
// for a render that does not swap anything in, such as an install in place. The recorded hashes
// stay.
func (s *Staged) ClearFailures() error {
	if len(s.states) == 0 {
		return nil
	}
	return updateStatus(s.root, func(st map[string]Status) {
		for name := range s.states {
			if e, ok := st[name]; ok {
				e.Error = ""
				st[name] = e
			}
		}
	})
}

// Discard removes the staged outputs that were not swapped in.
func (s *Staged) Discard() {
	for name, dir := range s.staging {
		os.RemoveAll(dir)
		delete(s.staging, name)
	}
}

// replaceable reports whether a swap may replace dir although the output does not set Replace. This
// is the case for an empty directory, such as one from a tmpfiles rule, and for a link to an
// earlier render below rendered.
func replaceable(dir string, info fs.FileInfo, link, rendered string) bool {
	switch {
	case info.Mode()&fs.ModeSymlink != 0:
		return filepath.Dir(link) == rendered
	case info.IsDir():
		entries, err := os.ReadDir(dir)
		return err == nil && len(entries) == 0
	}
	return false
}

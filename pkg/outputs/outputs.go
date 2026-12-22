// Package outputs runs programs of an image's store that read a node's config documents.
//
// Each output in /etc/chalkos/outputs.json has a renderer that writes a service's config files into
// a directory, and optionally a check of these files. Outputs are staged first. Once the delivery
// is stored, they are swapped in by renaming a symlink, so a service never reads half an output.
// They are rendered again at boot because /run is a tmpfs.
//
// Each validator in /etc/chalkos/validators.json only checks the config and writes no files.
// Validators run after the change rules and before the renderers, but not at boot. They are called
// as
//
//	<program> validate <name>
//
// Every program reads one JSON object on standard input: {"node": {"name": …}, "documents":
// {"<Kind>": [<document>, …]}}. It has the documents of the program's input kinds, sorted by name
// and with their defaults. Secrets are left out, and every other secret value is hashed.
//
// A program refuses a config by printing a pkg/refusals report on standard output, whatever its
// exit status. Without a report, any exit status but 0 is a failure, which also refuses the config.
// Standard error goes to the journal.
package outputs

import (
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/chalkos-dev/chalkos/pkg/jsonfile"
)

const (
	// DefaultRoot is where a node renders its outputs. The files of each output are below
	// DefaultRoot/.rendered, and the output's dir links to them.
	DefaultRoot = "/run/chalkos/outputs"
	// MaxSize limits the total size of an output's files in bytes. They are stored on /run, which
	// is a tmpfs.
	MaxSize = 16 << 20
)

// Definition is an output declared in outputs.json.
type Definition struct {
	// Inputs are the names of the kinds whose documents the renderer reads.
	Inputs []string `json:"inputs"`
	// Render is a program of the image's store with its arguments. It writes the output's files
	// into $OUT. Check is an optional second program that reads the files there and fails if it
	// refuses them.
	Render []string `json:"render"`
	Check  []string `json:"check"`
	// Dir is where services read the files. It is a link to the directory with the files.
	Dir string `json:"dir"`
	// User, Group and Mode are the owner, group and octal mode of the files.
	User  string `json:"user"`
	Group string `json:"group"`
	Mode  string `json:"mode"`
	// Replace lets a swap replace anything at dir. The networkd output needs this because other
	// programs write to /run/systemd/network. Without it, a swap only replaces an empty directory
	// or a link to an earlier render, or creates a missing dir.
	Replace bool `json:"replace,omitempty"`
}

// Read reads the outputs an image declares. root is where the node renders them, normally
// DefaultRoot. A missing file means no outputs.
func Read(path, root string) (map[string]Definition, error) {
	defs, err := jsonfile.ReadDefs(path, string(RoleOutput), func(name string, d Definition) error { return d.check(name, root) })
	if err != nil {
		return nil, err
	}
	var errs []error
	names := slices.Sorted(maps.Keys(defs))
	for _, name := range names {
		for _, other := range names {
			dir, in := defs[name].Dir, defs[other].Dir
			switch {
			case other < name && dir == in:
				errs = append(errs, fmt.Errorf("%s: output %s: the dir %q is the dir of the output %s", path, name, dir, other))
			case strings.HasPrefix(dir, in+"/"):
				errs = append(errs, fmt.Errorf("%s: output %s: the dir %q is inside the dir of the output %s", path, name, dir, other))
			}
		}
	}
	if len(errs) > 0 {
		return nil, errors.Join(errs...)
	}
	return defs, nil
}

// check refuses a definition that chalkd could not carry out: one that checkDefinition refuses, a
// dir it must not replace, or a mode that is not an octal number.
func (d Definition) check(name, root string) error {
	programs := map[string][]string{partRenderer: d.Render}
	if len(d.Check) > 0 {
		programs[partCheck] = d.Check
	}
	if err := checkDefinition(name, d.Inputs, programs); err != nil {
		return err
	}
	if err := checkDir(name, d.Dir, root); err != nil {
		return err
	}
	if _, err := d.mode(); err != nil {
		return err
	}
	return nil
}

// runOwned are the directories below /run where systemd, NixOS and chalkd keep their state. An
// output's dir must not be one of them or inside one. The only exception is networkd's
// /run/systemd/network.
var runOwned = []string{"systemd", "credentials", "chalkd", "wrappers", "current-system", "booted-system", "user", "dbus", "udev", "keys", "lock", "log"}

// checkDir refuses a dir that a swap could not safely replace with a link. An output's dir must:
//   - be a clean path below /run, which is a tmpfs
//   - have no component that starts with a dot, as chalkd's own links do
//   - not be in a directory of runOwned
//   - if it is in /run/chalkos, where the config and credentials are, be root/<name> or below it
func checkDir(name, dir, root string) error {
	chalkos := filepath.Dir(root)
	run := filepath.Dir(chalkos)
	rest, ok := strings.CutPrefix(dir, run+"/")
	if !ok || filepath.Clean(dir) != dir || slices.ContainsFunc(strings.Split(rest, "/"), func(c string) bool { return strings.HasPrefix(c, ".") }) {
		return fmt.Errorf("the dir %q must be a clean path below %s with no component that starts with a dot", dir, run)
	}
	if top, _, _ := strings.Cut(rest, "/"); slices.Contains(runOwned, top) && dir != run+"/systemd/network" {
		return fmt.Errorf("the dir %q takes %s/%s or a path below it, which systemd, NixOS or chalkd own", dir, run, top)
	}
	own := filepath.Join(root, name)
	if (dir == chalkos || strings.HasPrefix(dir, chalkos+"/")) && dir != own && !strings.HasPrefix(dir, own+"/") {
		return fmt.Errorf("the dir %q is in %s, where an output may take only %s", dir, chalkos, own)
	}
	return nil
}

func (d Definition) mode() (fs.FileMode, error) {
	m, err := strconv.ParseUint(d.Mode, 8, 32)
	if err != nil || m > 0o777 {
		return 0, fmt.Errorf("the mode %q is no octal file mode", d.Mode)
	}
	return fs.FileMode(m), nil
}

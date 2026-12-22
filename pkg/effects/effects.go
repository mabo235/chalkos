// Package effects reads what an image declares about its services. services.json lists the units
// that are granted config kinds. effects.json says what a delivery does to those units and to
// chalkd.
package effects

import (
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"

	"github.com/chalkos-dev/chalkos/pkg/command"
	"github.com/chalkos-dev/chalkos/pkg/jsonfile"
)

// Service is a unit in /etc/chalkos/services.json that is granted config kinds. chalkd writes the
// documents of these kinds below /run/chalkos/config. It writes the values that their secretRefs
// refer to into the unit's credentials. A grant never restarts the unit; only an effect does.
type Service struct {
	Kinds []string `json:"kinds"`
}

// Hint says why an effect's units may fail to restart. The reason is Text, followed by the content
// of File if there is one. If that file is missing or empty, the hint is not shown.
type Hint struct {
	Text string `json:"text"`
	File string `json:"file"`
}

// Definition is an effect in /etc/chalkos/effects.json. It is due if one of Outputs or Kinds
// changed or the CEL rule When is true. chalkd then reloads the units of Reload, runs Run and
// restarts the units of Restart. With Start, it also starts those that are not running.
type Definition struct {
	Outputs []string   `json:"outputs"`
	Kinds   []string   `json:"kinds"`
	When    string     `json:"when"`
	Restart []string   `json:"restart"`
	Reload  []string   `json:"reload"`
	Run     []string   `json:"run"`
	Start   bool       `json:"start"`
	Hint    *Hint      `json:"hint"`
	After   []string   `json:"after,omitempty"`
	WaitFor *Readiness `json:"waitFor,omitempty"`
}

// ReadServices reads the image's services.json. It refuses a grant of Secret, and a grant to a name
// that cannot be used for the directory of the unit's credentials. If the file is missing, no unit
// is granted a kind. A unit that is granted a withheld kind gets its documents as credentials.
func ReadServices(path string) (map[string]Service, error) {
	return jsonfile.ReadDefs(path, "service", func(unit string, s Service) error {
		switch {
		case unit == "" || strings.HasPrefix(unit, ".") || strings.ContainsAny(unit, "/\x00"):
			return errors.New("the name is no unit's name")
		case slices.Contains(s.Kinds, "Secret"):
			return errors.New("it is granted Secret documents, whose values a unit reads as the credentials its kinds name")
		}
		return nil
	})
}

// Read reads the image's effects.json. It refuses an effect that chalkd could not run. It also
// refuses two effects with different hints for the same unit, because chalkd looks up hints by
// unit. If the file is missing, the image has no effects.
func Read(path string) (map[string]Definition, error) {
	effects, err := jsonfile.ReadDefs(path, "effect", func(_ string, d Definition) error { return d.Check() })
	if err != nil {
		return nil, err
	}
	var errs []error
	// hinted has, for each unit with a hint, the first effect that gives it one.
	hinted := map[string]string{}
	for _, name := range slices.Sorted(maps.Keys(effects)) {
		d := effects[name]
		if d.Hint == nil {
			continue
		}
		for _, unit := range d.Restart {
			first, ok := hinted[unit]
			switch {
			case !ok:
				hinted[unit] = name
			case *effects[first].Hint != *d.Hint:
				errs = append(errs, fmt.Errorf("%s: effects %s and %s give %s different hints", path, first, name, unit))
			}
		}
	}
	if len(errs) > 0 {
		return nil, errors.Join(errs...)
	}
	if err := validateSchedule(effects); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return effects, nil
}

// Check returns an error if chalkd could not run the effect as declared:
//
//   - nothing triggers it, or it does nothing;
//   - a unit has an invalid name;
//   - a hint has no text or a relative file;
//   - the program of Run is neither a bare program name nor a path in the image's store.
func (d Definition) Check() error {
	if len(d.Outputs) == 0 && len(d.Kinds) == 0 && d.When == "" {
		return errors.New("it has none of outputs, kinds and when, so nothing triggers it")
	}
	if len(d.Restart) == 0 && len(d.Reload) == 0 && len(d.Run) == 0 {
		return errors.New("it restarts, reloads and runs nothing")
	}
	for _, unit := range slices.Concat(d.Restart, d.Reload) {
		if unit == "" || strings.ContainsAny(unit, " /") || !strings.Contains(unit, ".") {
			return fmt.Errorf("%q is no unit name, such as bird.service", unit)
		}
	}
	if d.Hint != nil {
		switch {
		case d.Hint.Text == "":
			return errors.New("its hint has no text")
		case d.Hint.File != "" && !filepath.IsAbs(d.Hint.File):
			return fmt.Errorf("its hint's file %q is no absolute path", d.Hint.File)
		}
	}
	if d.WaitFor != nil {
		if err := d.WaitFor.check(); err != nil {
			return err
		}
	}
	if len(d.Run) > 0 {
		switch program := d.Run[0]; {
		case program == "":
			return errors.New("the command to run names no program")
		case strings.Contains(program, "/") && !command.InStore(program):
			return fmt.Errorf("the command %q names %s, which is neither a program of the image's store nor a bare program name", strings.Join(d.Run, " "), program)
		}
	}
	return nil
}

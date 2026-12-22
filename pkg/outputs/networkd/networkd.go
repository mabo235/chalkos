// Package networkd renders the built-in output networkd. Each Link, NetDev and Network document of
// a node's config becomes a systemd-networkd unit, named after the document with the suffix of its
// kind. chalkos-render networkd runs it.
//
// A flavor may need networkd units of its own, such as a VRF's .netdev, or extra keys in a Network.
// Its renderer then renders the documents with Render, adds its units with Units.Add and
// Units.Append, and writes everything with Units.Write. That output replaces the image's networkd
// output.
package networkd

import (
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/chalkos-dev/chalkos/pkg/networkdschema"
	"github.com/chalkos-dev/chalkos/pkg/outputs/render"
)

// Kinds are the networkd kinds Render reads, with the file suffix of their units, in rendering
// order.
var Kinds = []struct{ Kind, Suffix string }{{"Link", ".link"}, {"NetDev", ".netdev"}, {"Network", ".network"}}

// Units maps the file name of a unit, such as 10-lan.network, to its content.
type Units map[string]string

// Key is a key of a section and its value.
type Key struct{ Name, Value string }

// Section is a section of a unit file. Keys are written in this order, and a key may repeat.
type Section struct {
	Name string
	Keys []Key
}

// Render renders each Link, NetDev and Network document as a unit. byKind has the documents of an
// output's input by kind, decoded with exact numbers (jsonfile.DecodeExact).
//
// schemas is the directory of the image's schemas. The names of sections and keys come from the
// annotations x-chalkos-networkd-section and x-chalkos-networkd-key there.
//
// [Match] comes first, and the other sections and all keys are sorted by name. Repeated sections
// and keys stay in the order of their list.
func Render(schemas string, byKind map[string]any) (Units, error) {
	units := Units{}
	for _, k := range Kinds {
		docs, _ := byKind[k.Kind].([]any)
		if len(docs) == 0 {
			continue
		}
		names, err := readNames(schemas, k.Kind)
		if err != nil {
			return nil, err
		}
		for _, d := range docs {
			doc, _ := d.(map[string]any)
			name, err := render.DocumentName(k.Kind, doc)
			if err != nil {
				return nil, err
			}
			sections, err := documentSections(k.Kind+" "+name, doc, names)
			if err != nil {
				return nil, err
			}
			units[name+k.Suffix] = format(sections)
		}
	}
	return units, nil
}

// Add adds a unit with the given sections. It fails if the unit already exists, for example because
// a document rendered it.
func (u Units) Add(name string, sections ...Section) error {
	if _, ok := u[name]; ok {
		return fmt.Errorf("the unit %s exists already; Append adds sections to it", name)
	}
	return u.Append(name, sections...)
}

// Append adds sections at the end of a unit, and creates the unit if it does not exist. networkd
// merges the keys of a repeated single section such as [Network]. It reads each [Route] or
// [Address] as an additional route or address.
func (u Units) Append(name string, sections ...Section) error {
	for _, s := range sections {
		if err := s.check(); err != nil {
			return render.Within(name, err)
		}
	}
	u[name] += format(sections)
	return nil
}

// Write writes the units to the directory out, which is the output's $OUT.
func (u Units) Write(out string) error {
	for _, name := range slices.Sorted(maps.Keys(u)) {
		if !filepath.IsLocal(name) {
			return fmt.Errorf("%q is no file name below $OUT", name)
		}
		path := filepath.Join(out, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(path, []byte(u[name]), 0o644); err != nil {
			return err
		}
	}
	return nil
}

// check guards against a section name, key or value that would end its line or section.
func (s Section) check() error {
	if s.Name == "" || strings.ContainsAny(s.Name, "[]\n\r") {
		return render.InternalErrorf("%q is no section name", s.Name)
	}
	for _, k := range s.Keys {
		if k.Name == "" || strings.ContainsAny(k.Name, "=\n\r") {
			return render.InternalErrorf("[%s]: %q is no key", s.Name, k.Name)
		}
		if _, err := render.UnitValue(k.Value); err != nil {
			return render.Within(fmt.Sprintf("[%s] %s", s.Name, k.Name), err)
		}
	}
	return nil
}

// format returns sections in unit file syntax, each followed by an empty line.
func format(sections []Section) string {
	var b strings.Builder
	for _, s := range sections {
		fmt.Fprintf(&b, "[%s]\n", s.Name)
		for _, k := range s.Keys {
			fmt.Fprintf(&b, "%s=%s\n", k.Name, k.Value)
		}
		b.WriteString("\n")
	}
	return b.String()
}

// readNames reads the systemd names of sections and keys from the kind's schema in the directory
// dir. The result is keyed by the section's field.
func readNames(dir, kind string) (map[string]networkdschema.Section, error) {
	path := filepath.Join(dir, "networkd.chalkos.dev_v1alpha1_"+kind+".json")
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("the image's networkd schema: %w", err)
	}
	var raw map[string]any
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, fmt.Errorf("the image's networkd schema %s: %w", path, err)
	}
	return networkdschema.Names(raw), nil
}

// documentSections returns the sections of doc in the order of a unit. what describes the document
// in errors.
func documentSections(what string, doc map[string]any, names map[string]networkdschema.Section) ([]Section, error) {
	spec, _ := doc["spec"].(map[string]any)
	type section struct {
		name string
		keys map[string]string
		body map[string]any
	}
	var raw []section
	for yamlName, v := range spec {
		name := names[yamlName].Name
		// The schema refuses spec properties without this annotation. If a document got past the
		// schema, it must not render an empty section name.
		if name == "" {
			return nil, render.InternalErrorf("%s: spec.%s has no x-chalkos-networkd-section annotation", what, yamlName)
		}
		for _, body := range render.OneOrMany(v) {
			m, _ := body.(map[string]any)
			raw = append(raw, section{name: name, keys: names[yamlName].Keys, body: m})
		}
	}
	slices.SortStableFunc(raw, func(x, y section) int {
		a, b := x.name, y.name
		if (a == "Match") != (b == "Match") {
			if a == "Match" {
				return -1
			}
			return 1
		}
		return strings.Compare(a, b)
	})
	sections := make([]Section, 0, len(raw))
	for _, sec := range raw {
		keys := make([]Key, 0, len(sec.body))
		for yamlKey, v := range sec.body {
			key := sec.keys[yamlKey]
			// As with the section name, a key without the annotation fails, so that no empty key is
			// rendered.
			if key == "" {
				return nil, render.InternalErrorf("%s: %s.%s has no x-chalkos-networkd-key annotation", what, sec.name, yamlKey)
			}
			for _, v := range render.OneOrMany(v) {
				value, err := render.UnitValue(v)
				if err != nil {
					return nil, render.Within(fmt.Sprintf("%s: %s.%s", what, sec.name, key), err)
				}
				keys = append(keys, Key{key, value})
			}
		}
		slices.SortStableFunc(keys, func(a, b Key) int { return strings.Compare(a.Name, b.Name) })
		sections = append(sections, Section{sec.name, keys})
	}
	return sections, nil
}

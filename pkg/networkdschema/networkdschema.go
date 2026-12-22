// Package networkdschema generates the spec schemas of chalkos's networkd kinds. Its source is
// systemd's gperf tables, which list the sections and keys networkd accepts. Documents spell the
// names in camelCase. Each schema also records the systemd spelling, so that chalkos-render can
// write the unit files.
package networkdschema

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"maps"
	"regexp"
	"slices"
	"strings"
	"unicode"
)

// SectionKeyword and KeyKeyword are the schema keywords that record systemd names. SectionKeyword
// is on a section's spec field and on the section's definition. KeyKeyword is on the field of each
// key.
const (
	SectionKeyword = "x-chalkos-networkd-section"
	KeyKeyword     = "x-chalkos-networkd-key"
)

// Entry is a Section.Key pair that a gperf table accepts.
type Entry struct {
	Section string
	Key     string
}

var (
	entryLine   = regexp.MustCompile(`^([A-Za-z0-9-]+)\.([A-Za-z0-9-]+),`)
	commentLine = regexp.MustCompile(`^\s*/\*.*\*/\s*$`)
)

// Parse reads the entries of a gperf table: the lines after the first %% line that start with
// Section.Key. Any other line there must be blank or a /* … */ comment. This way a change to
// gperf's table syntax is an error and does not look like an empty table.
func Parse(r io.Reader) ([]Entry, error) {
	s := bufio.NewScanner(r)
	body := false
	lineNo := 0
	var entries []Entry
	for s.Scan() {
		lineNo++
		line := s.Text()
		if strings.HasPrefix(line, "%%") {
			if body {
				break
			}
			body = true
			continue
		}
		if !body {
			continue
		}
		switch {
		case entryLine.MatchString(line):
			m := entryLine.FindStringSubmatch(line)
			entries = append(entries, Entry{Section: m[1], Key: m[2]})
		case strings.TrimSpace(line) == "", commentLine.MatchString(line):
		default:
			return nil, fmt.Errorf("line %d: neither a Section.Key entry, a comment nor blank: %q", lineNo, line)
		}
	}
	if err := s.Err(); err != nil {
		return nil, err
	}
	if len(entries) == 0 {
		return nil, errors.New("no Section.Key entries in the table")
	}
	return entries, nil
}

// CamelCase returns the spelling of a networkd name in documents. It removes dashes and lowercases
// the leading word or acronym, including a version suffix: MACAddress becomes macAddress, SR-IOV
// becomes sriov and IPv6AcceptRA becomes ipv6AcceptRA. A leading IPoIB or MACsec is lowercased as a
// whole, so MACsecReceiveAssociation becomes macsecReceiveAssociation.
func CamelCase(name string) string {
	return lowerLeading(strings.ReplaceAll(name, "-", ""))
}

// mixedCasePrefixes are leading words with mixed case. The general rule lowercases all but the last
// capital of the leading run, which would split them in the wrong place.
var mixedCasePrefixes = []string{"MACsec", "IPoIB"}

func lowerLeading(word string) string {
	for _, prefix := range mixedCasePrefixes {
		if strings.HasPrefix(word, prefix) {
			return strings.ToLower(prefix) + word[len(prefix):]
		}
	}

	r := []rune(word)
	n := 0
	for n < len(r) && (unicode.IsUpper(r[n]) || unicode.IsDigit(r[n])) {
		n++
	}
	lower := n - 1
	switch {
	case n == len(r):
		// The whole word is the acronym: DHCP, LLDP, L2TP.
		lower = n
	case n <= 1:
		// A single leading capital starts an ordinary word: Name, Network.
		lower = 1
	case r[n] == 'v' && n+1 < len(r) && unicode.IsDigit(r[n+1]):
		// IPv4, IPv6, DHCPv4 and DHCPv6 are lowercased together with their version digit.
		lower = n
	}
	for i := 0; i < lower; i++ {
		r[i] = unicode.ToLower(r[i])
	}
	return string(r)
}

// scalarSchema returns the schema of a key's value, which networkd parses from text. A string must
// not contain a line break, which would end the key in the unit file. Each call returns a new map,
// so keys do not share one.
func scalarSchema() map[string]any {
	return map[string]any{"type": []any{"string", "integer", "boolean"}, "pattern": "^[^\r\n]*$"}
}

func oneOrMany(item map[string]any) map[string]any {
	return map[string]any{"anyOf": []any{item, map[string]any{"type": "array", "items": item}}}
}

// SpecSchema returns {"spec": …, "$defs": …}. "spec" is the schema of a kind's spec, with one
// property per section. "$defs" has one definition per section. A section is an object, or a list
// of objects because networkd allows sections such as [Address] and [Route] to repeat.
func SpecSchema(entries []Entry) (map[string]any, error) {
	keys := map[string]map[string]bool{}
	for _, e := range entries {
		if keys[e.Section] == nil {
			keys[e.Section] = map[string]bool{}
		}
		keys[e.Section][e.Key] = true
	}
	defs := map[string]any{}
	specProps := map[string]any{}
	sectionOf := map[string]string{}
	for _, section := range slices.Sorted(maps.Keys(keys)) {
		yamlSection := CamelCase(section)
		if other, ok := sectionOf[yamlSection]; ok {
			return nil, fmt.Errorf("sections %s and %s are both %s in YAML", other, section, yamlSection)
		}
		sectionOf[yamlSection] = section

		props := map[string]any{}
		keyOf := map[string]string{}
		for _, key := range slices.Sorted(maps.Keys(keys[section])) {
			yamlKey := CamelCase(key)
			if other, ok := keyOf[yamlKey]; ok {
				return nil, fmt.Errorf("section %s: keys %s and %s are both %s in YAML", section, other, key, yamlKey)
			}
			keyOf[yamlKey] = key
			prop := oneOrMany(scalarSchema())
			prop[KeyKeyword] = key
			props[yamlKey] = prop
		}
		defs[section] = map[string]any{
			"type":                 "object",
			"properties":           props,
			"additionalProperties": false,
			SectionKeyword:         section,
		}
		sectionProp := oneOrMany(map[string]any{"$ref": "#/$defs/" + section})
		// The section name is repeated on the property, beside its anyOf, so a renderer can read it
		// there without following the $ref. Keys do the same with x-chalkos-networkd-key.
		sectionProp[SectionKeyword] = section
		specProps[yamlSection] = sectionProp
	}
	return map[string]any{
		"spec": map[string]any{
			"type":                 "object",
			"properties":           specProps,
			"additionalProperties": false,
		},
		"$defs": defs,
	}, nil
}

// Section holds the systemd names of a networkd section and its keys. Keys maps a key's field in
// the schema to its systemd name.
type Section struct {
	Name string
	Keys map[string]string
}

// Names reads the systemd names of the sections and keys from the schema of a networkd kind. The
// result is keyed by the section's field in the spec. It only understands the layout SpecSchema
// writes, and uses only the standard library because chalkos-render needs it.
func Names(kindSchema map[string]any) map[string]Section {
	spec, _ := field(kindSchema, "properties", "spec", "properties").(map[string]any)
	names := map[string]Section{}
	for name, prop := range spec {
		section, _ := field(prop, SectionKeyword).(string)
		if section == "" {
			continue
		}
		keys := map[string]string{}
		props, _ := field(kindSchema, "$defs", section, "properties").(map[string]any)
		for key, p := range props {
			if spelling, _ := field(p, KeyKeyword).(string); spelling != "" {
				keys[key] = spelling
			}
		}
		names[name] = Section{Name: section, Keys: keys}
	}
	return names
}

// field returns the value at the path keys below v, or nil if part of the path is missing.
func field(v any, keys ...string) any {
	for _, k := range keys {
		m, _ := v.(map[string]any)
		v = m[k]
	}
	return v
}

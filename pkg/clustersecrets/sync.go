package clustersecrets

import (
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/chalkos-dev/chalkos/pkg/materials"
)

// What Sync, Prune and Missing can report about a material.
const (
	Generated          = "generated"
	Orphaned           = "orphaned"
	DeclaredAgain      = "declared again"
	RotateToAdopt      = "rotate to adopt"
	Removed            = "removed"
	DeclarationsUnread = "declarations not read"
	Lacking            = "missing"
	OtherType          = "of another type"
)

// Change is what Sync or Prune did to a material, or what Missing found. chalkctl prints it.
type Change struct {
	Material string
	Type     materials.Type
	// Description is the material's type and parameters, such as "random, 32 bytes". It is only the
	// type if the declaration is not available.
	Description string
	// What is "generated", "orphaned", "declared again", "rotate to adopt", "removed",
	// "declarations not read", "missing" or "of another type".
	What   string
	Detail string
}

// Changed reports whether the file was changed. It is false for a rotation to adopt, for
// declarations that were not read, and for a material that is missing or of another type.
func (c Change) Changed() bool {
	return c.What != RotateToAdopt && c.What != DeclarationsUnread && c.What != Lacking && c.What != OtherType
}

// AnyChanged reports whether any of the changes changed the file.
func AnyChanged(changes []Change) bool {
	return slices.ContainsFunc(changes, Change.Changed)
}

// Sync updates the materials in the file to match the declarations of the cluster's images. It
// generates missing materials and marks materials as orphaned that no image declares any more. It
// also reports materials whose generation parameters changed, which only a rotation can adopt. It
// never replaces a value.
//
// If d is nil, because the images are not available, nothing changes. Sync fails without changing
// anything if the declarations are for another flavor, if a material has another type in the file,
// or if the result does not pass Validate. It does not increase StoreVersion; the command that
// writes the file does.
func (s *Secrets) Sync(d *materials.Declarations, now time.Time) ([]Change, error) {
	if d == nil {
		return []Change{{What: DeclarationsUnread}}, nil
	}
	if err := s.CheckFlavor(d.Flavor); err != nil {
		return nil, err
	}
	next, err := s.Clone()
	if err != nil {
		return nil, err
	}
	changes, err := next.sync(d, now)
	if err != nil {
		return nil, err
	}
	if err := next.Validate(); err != nil {
		return nil, fmt.Errorf("the synced secrets file: %w", err)
	}
	*s = next
	return changes, nil
}

// CheckFlavor returns an error if flavor differs from the file's. The flavor of a cluster cannot
// change.
func (s Secrets) CheckFlavor(flavor string) error {
	if s.Flavor != flavor {
		return fmt.Errorf("cluster %s: the secrets file holds it as a cluster of %s and the documents as one of %s; a cluster keeps its flavor", s.Cluster, flavorName(s.Flavor), flavorName(flavor))
	}
	return nil
}

func flavorName(flavor string) string {
	if flavor == "" {
		return "no flavor"
	}
	return "the flavor " + flavor
}

// sync updates the materials to match the declarations.
func (s *Secrets) sync(d *materials.Declarations, now time.Time) ([]Change, error) {
	name := s.Cluster
	var changes []Change
	for _, m := range slices.Sorted(maps.Keys(d.Materials)) {
		declared := d.Materials[m]
		change := Change{Material: m, Type: declared.Type, Description: declared.Describe()}
		have := s.Materials[m]
		switch {
		case have == nil:
			v, err := GenerateValue(declared, now)
			if err != nil {
				return nil, fmt.Errorf("cluster %s: material %s: %w", name, m, err)
			}
			if s.Materials == nil {
				s.Materials = map[string]*Material{}
			}
			s.Materials[m] = &Material{Type: declared.Type, Current: v, Declaration: declared.Digest()}
			change.What = Generated
		case have.Type != declared.Type:
			return nil, fmt.Errorf("cluster %s: material %s is %s in the secrets file and %s in the image's declarations; a material keeps its type, so declare a new name", name, m, have.Type, declared.Type)
		case have.Orphaned:
			have.Orphaned = false
			change.What = DeclaredAgain
		}
		if change.What != "" {
			changes = append(changes, change)
		}
		if have != nil && have.Declaration != "" && have.Declaration != declared.Digest() {
			changes = append(changes, Change{Material: m, Type: declared.Type, Description: declared.Describe(), What: RotateToAdopt,
				Detail: fmt.Sprintf("generation parameters changed (declaration %s → %s)", shortDigest(have.Declaration), shortDigest(declared.Digest()))})
		}
	}
	for _, m := range slices.Sorted(maps.Keys(s.Materials)) {
		have := s.Materials[m]
		if _, ok := d.Materials[m]; ok || have.Orphaned {
			continue
		}
		have.Orphaned = true
		changes = append(changes, Change{Material: m, Type: have.Type, Description: string(have.Type), What: Orphaned})
	}
	return changes, nil
}

// shortDigest shortens a digest to its first twelve hex digits for printing.
func shortDigest(digest string) string {
	if digest == "" {
		return "none"
	}
	if len(digest) > len("sha256:")+12 {
		return digest[:len("sha256:")+12] + "…"
	}
	return digest
}

// Prune removes the orphaned materials. If d, the current declarations of the cluster's images,
// declares one of them again, Prune keeps it and only clears its mark.
func (s *Secrets) Prune(d *materials.Declarations) []Change {
	s.own()
	var changes []Change
	for _, m := range slices.Sorted(maps.Keys(s.Materials)) {
		have := s.Materials[m]
		if !have.Orphaned {
			continue
		}
		if d != nil {
			if declared, ok := d.Materials[m]; ok {
				have.Orphaned = false
				changes = append(changes, Change{Material: m, Type: have.Type, Description: declared.Describe(), What: DeclaredAgain})
				continue
			}
		}
		delete(s.Materials, m)
		changes = append(changes, Change{Material: m, Type: have.Type, Description: string(have.Type), What: Removed})
	}
	return changes
}

// Missing returns, in name order, the declared materials that the file lacks or has marked as
// orphaned. Sync fixes both. It also returns the materials that the file has with another type,
// which Sync cannot fix.
func (s Secrets) Missing(d *materials.Declarations) []Change {
	if d == nil {
		return nil
	}
	var missing []Change
	for _, m := range slices.Sorted(maps.Keys(d.Materials)) {
		declared := d.Materials[m]
		change := Change{Material: m, Type: declared.Type, Description: declared.Describe(), What: Lacking}
		if have := s.Materials[m]; have != nil {
			switch {
			case have.Type != declared.Type:
				change.What, change.Detail = OtherType, fmt.Sprintf("%s in the secrets file", have.Type)
			case !have.Orphaned:
				continue
			}
		}
		missing = append(missing, change)
	}
	return missing
}

// Adopt lists the materials whose generation parameters differ from the declarations. A rotation
// adopts the new parameters.
func (s Secrets) Adopt(d *materials.Declarations) []Change {
	if d == nil {
		return nil
	}
	var adopt []Change
	for _, m := range slices.Sorted(maps.Keys(d.Materials)) {
		declared := d.Materials[m]
		if have := s.Materials[m]; have != nil && have.Type == declared.Type && have.Declaration != "" && have.Declaration != declared.Digest() {
			adopt = append(adopt, Change{Material: m, Type: declared.Type, Description: declared.Describe(), What: RotateToAdopt})
		}
	}
	return adopt
}

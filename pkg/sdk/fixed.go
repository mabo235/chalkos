package sdk

import (
	"errors"
	"fmt"
	"reflect"
	"slices"

	"github.com/chalkos-dev/chalkos/pkg/config"
	"github.com/chalkos-dev/chalkos/pkg/schema"
)

// FixedChange is a change to a field that must be the same on every node of a cluster. The image's
// schema marks such fields with x-chalkos-fixed. Path is the field's path in the document, such as
// spec.domain. Old and New are JSON values with the image's defaults filled in and integers in
// plain digits. They are nil when the field has no value: it is left out and has no default, it is
// null, or it lies below a group that is null or left out.
type FixedChange struct {
	Kind, Name, Path string
	Old, New         any
}

// FixedChanges returns the changes from old to next in the fields that must be the same on every
// node of a cluster. old and next are the documents of one node at two times. It is
// FixedChangesBetween with c on both sides.
func FixedChanges(c Contract, old, next []config.Document) ([]FixedChange, error) {
	return FixedChangesBetween(c, c, old, next)
}

// FixedChangesBetween returns the changes from old to next in the fields that must be the same on
// every node of a cluster. old and next are the documents of one node at two times, or of two
// nodes. oldC and nextC are the contracts of their images. A field counts if either contract marks
// it.
//
// Changes come in the order of next's documents. Within a document they are depth first, with the
// fields of each level in name order. A list or a map is compared as a whole.
//
// Documents are paired by kind and name. For a kind that a node holds only once, the name does not
// matter. A document that exists on only one side is not a change, because the kinds' own rules
// cover documents that come and go.
//
// Each side takes the defaults of its own contract. Two nodes that both leave a field out therefore
// differ when their images have different defaults for it. A kind that only one contract declares
// has that contract's marks, and the other side is compared without defaults. A kind that neither
// contract declares has no marks.
//
// FixedChangesBetween refuses contracts that disagree on whether a node holds a kind once or
// several times, since they pair its documents by different rules. The error names the kind. This
// does not depend on whether the documents contain the kind.
//
// The generator of the kinds puts no mark below a union of types, except for a nullable one. A
// marked field therefore has its value whichever branch the document takes.
//
// The documents must come from config.Parse, whose numbers are json.Numbers. Each side must already
// be valid against its contract's schemas; this is not checked here. Values are compared after the
// defaults are filled in, so a field written as null differs from a field left out that has a
// default. Integers are compared by value, even if a default is written as 1.0. Other numbers are
// compared by spelling, so 0.5 differs from 5e-1.
func FixedChangesBetween(oldC, nextC Contract, old, next []config.Document) ([]FixedChange, error) {
	if oldC.Image == nil || oldC.Image.Schemas == nil || nextC.Image == nil || nextC.Image.Schemas == nil {
		return nil, errors.New("the contract holds no schemas, so it marks no field that every node holds alike")
	}
	oldS, nextS := oldC.Image.Schemas, nextC.Image.Schemas
	for _, kOld := range oldS.Kinds() {
		if k, ok := nextS.Kind(kOld.APIVersion, kOld.Kind); ok && k.Multiple != kOld.Multiple {
			return nil, fmt.Errorf("the images declare %s (%s) differently: one holds several per node, the other one", k.Kind, k.APIVersion)
		}
	}
	marks := map[schema.Kind][][]string{}
	var out []FixedChange
	for _, d := range next {
		kOld, inOld := oldS.Kind(d.APIVersion, d.Kind)
		k, inNext := nextS.Kind(d.APIVersion, d.Kind)
		if !inNext {
			if !inOld {
				continue
			}
			k = kOld
		}
		paths, ok := marks[k]
		if !ok {
			paths = fixedPaths(k.APIVersion, k.Kind, oldS, nextS)
			marks[k] = paths
		}
		if len(paths) == 0 {
			continue
		}
		o, ok := counterpart(k, old, d)
		if !ok {
			continue
		}
		before, err := defaulted(oldS, inOld, o)
		if err != nil {
			return nil, err
		}
		after, err := defaulted(nextS, inNext, d)
		if err != nil {
			return nil, err
		}
		for _, p := range paths {
			was, is := config.Integral(valueAt(before, p)), config.Integral(valueAt(after, p))
			if !reflect.DeepEqual(was, is) {
				out = append(out, FixedChange{Kind: d.Kind, Name: d.Name, Path: schema.FieldPath(p), Old: was, New: is})
			}
		}
	}
	return out, nil
}

// defaulted returns d's object with the defaults of s filled in. If s does not declare d's kind, as
// declared says, the object is returned unchanged.
func defaulted(s *schema.Schemas, declared bool, d config.Document) (map[string]any, error) {
	if !declared {
		return d.Object, nil
	}
	filled, err := s.Default(d.Object)
	if err != nil {
		return nil, fmt.Errorf("%s %s: %w", d.Kind, d.Name, err)
	}
	return filled, nil
}

// fixedPaths returns the paths of the fields that x-chalkos-fixed marks in any of the schemas,
// depth first in name order. A path has one property name per level.
//
// Each walk covers the whole schema, including every branch of an anyOf. A nullable field has its
// mark on the anyOf, and a field inside a nullable group has it on its own node below one. The walk
// stops at a marked field. It does not enter the items of a list or the values of a map, which are
// compared as a whole.
//
// The same path can be found twice, in two branches of an anyOf or in two schemas, and is kept
// once. Sorting the paths gives depth-first order.
func fixedPaths(apiVersion, kind string, schemas ...*schema.Schemas) [][]string {
	var paths [][]string
	for _, s := range schemas {
		s.WalkSchema(apiVersion, kind, func(n schema.Node) bool {
			if len(n.Field) > 0 {
				if last := n.Field[len(n.Field)-1]; last == schema.ItemStep || last == schema.ValueStep {
					return false
				}
			}
			if n.Annotations().Fixed != schema.FixedCluster {
				return true
			}
			if !slices.ContainsFunc(paths, func(p []string) bool { return slices.Equal(p, n.Field) }) {
				paths = append(paths, slices.Clone(n.Field))
			}
			return false
		})
	}
	slices.SortFunc(paths, slices.Compare)
	return paths
}

// counterpart returns the document of old that d is compared with. It has the same kind and name,
// or only the same kind if a node holds the kind k once.
func counterpart(k schema.Kind, old []config.Document, d config.Document) (config.Document, bool) {
	if !k.Multiple {
		return config.Documents(old).Single(d.APIVersion, d.Kind)
	}
	i := slices.IndexFunc(old, func(o config.Document) bool {
		return o.APIVersion == d.APIVersion && o.Kind == d.Kind && o.Name == d.Name
	})
	if i < 0 {
		return config.Document{}, false
	}
	return old[i], true
}

// valueAt returns the value at path in the decoded document v, or nil if there is none. A path has
// one property name per level.
func valueAt(v any, path []string) any {
	for _, step := range path {
		m, ok := v.(map[string]any)
		if !ok {
			return nil
		}
		v = m[step]
	}
	return v
}

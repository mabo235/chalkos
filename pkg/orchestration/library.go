package orchestration

import (
	"fmt"
	"reflect"

	"cel.dev/cel-go/cel"
	"cel.dev/cel-go/common/operators"
	"cel.dev/cel-go/common/types"
	"cel.dev/cel-go/common/types/ref"
	"cel.dev/cel-go/common/types/traits"

	"github.com/chalkos-dev/chalkos/pkg/imageref"
)

// versionType is the result type of imageVersion and version: an object with major, minor and
// patch. Its values compare by version.
var versionType = types.NewObjectType("chalkos.orchestration.Version", traits.ComparerType)

var versionFields = map[string]*types.Type{"major": types.IntType, "minor": types.IntType, "patch": types.IntType}

// library returns the CEL functions of the descriptor itself, in addition to rules.Library. They
// parse the versions of image references and of facts, and compare them as versions.
func library() cel.EnvOption {
	v := []*cel.Type{versionType, versionType}
	// At runtime the standard library's operators call Compare. These overloads only let the type
	// check accept them.
	compare := func(id string, op string) cel.EnvOption {
		return cel.Function(op, cel.Overload(id, v, cel.BoolType))
	}
	return cel.Lib(lib{[]cel.EnvOption{
		cel.Function("imageVersion",
			cel.Overload("chalkos_string_to_image_version", []*cel.Type{cel.StringType}, versionType,
				cel.UnaryBinding(func(s ref.Val) ref.Val {
					r, err := imageref.Parse(string(s.(types.String)))
					if err != nil {
						return types.NewErr("imageVersion: %s has no version tag", s)
					}
					iv, err := r.Version()
					if err != nil {
						return types.NewErr("imageVersion: %s has no version tag", s)
					}
					return version{iv}
				}))),
		cel.Function("version",
			cel.Overload("chalkos_string_to_version", []*cel.Type{cel.StringType}, versionType,
				cel.UnaryBinding(func(s ref.Val) ref.Val {
					iv, err := imageref.ParseVersion(string(s.(types.String)))
					if err != nil {
						return types.NewErr("version: %v", err)
					}
					return version{iv}
				}))),
		cel.Function("minorsTo",
			cel.MemberOverload("chalkos_version_minors_to_version", v, cel.IntType,
				cel.BinaryBinding(func(a, b ref.Val) ref.Val {
					self, other := a.(version), b.(version)
					if self.Major != other.Major {
						return types.NewErr("minorsTo: %s and %s are of different majors", self, other)
					}
					return types.Int(other.Minor - self.Minor)
				}))),
		cel.Function("string",
			cel.Overload("chalkos_version_to_string", []*cel.Type{versionType}, cel.StringType,
				cel.UnaryBinding(func(a ref.Val) ref.Val { return types.String(a.(version).String()) }))),
		compare("chalkos_less_version", operators.Less),
		compare("chalkos_less_equals_version", operators.LessEquals),
		compare("chalkos_greater_version", operators.Greater),
		compare("chalkos_greater_equals_version", operators.GreaterEquals),
	}})
}

type lib struct{ opts []cel.EnvOption }

func (l lib) CompileOptions() []cel.EnvOption   { return l.opts }
func (lib) ProgramOptions() []cel.ProgramOption { return nil }

// version is a value of versionType. A suffix such as -rc.1 matters only for equality, not for
// ordering.
type version struct{ imageref.Version }

// String returns the version without a leading v, as facts report it: 1.37.3.
func (v version) String() string { return v.Release() }

// Compare orders versions by major, minor and patch.
func (v version) Compare(other ref.Val) ref.Val {
	o, ok := other.(version)
	if !ok {
		return types.MaybeNoSuchOverloadErr(other)
	}
	for _, d := range []int{v.Major - o.Major, v.Minor - o.Minor, v.Patch - o.Patch} {
		if d != 0 {
			return types.Int(max(-1, min(1, d)))
		}
	}
	return types.IntZero
}

func (v version) ConvertToNative(t reflect.Type) (any, error) {
	if t.Kind() == reflect.String {
		return v.String(), nil
	}
	return nil, fmt.Errorf("a version does not convert to %v", t)
}

func (v version) ConvertToType(t ref.Type) ref.Val {
	switch t {
	case types.StringType:
		return types.String(v.String())
	case types.TypeType:
		return versionType
	}
	return types.NewErr("a version does not convert to %s", t.TypeName())
}

func (v version) Equal(other ref.Val) ref.Val {
	o, ok := other.(version)
	return types.Bool(ok && o.Version == v.Version)
}

func (version) Type() ref.Type { return versionType }
func (v version) Value() any   { return v.Version }

// Get returns the major, minor or patch field.
func (v version) Get(field ref.Val) ref.Val {
	switch field {
	case types.String("major"):
		return types.Int(v.Major)
	case types.String("minor"):
		return types.Int(v.Minor)
	case types.String("patch"):
		return types.Int(v.Patch)
	}
	return types.NewErr("no such field %v of a version", field)
}

package rules

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"cel.dev/cel-go/cel"
	"cel.dev/cel-go/common"
	celast "cel.dev/cel-go/common/ast"
	"cel.dev/cel-go/common/types"
	"cel.dev/cel-go/common/types/ref"
	"cel.dev/cel-go/common/types/traits"
)

// documentFunction is the function that document(kind, name) expands to. The parser does not accept
// this name in the text of a rule, so rules can call it only through document.
const documentFunction = "@chalkos_document"

// documentConfig is the variable that document(kind, name) reads. It has the same value as config.
// The parser does not accept its name in a rule either, so a rule's own variable cannot shadow it.
// A loop or cel.bind variable called config would shadow config.
const documentConfig = "@chalkos_config"

// documents provides document(kind, name) to change rules. It returns the document of that kind and
// name in config, or null. The kind must be a string literal, which the macro resolves to its
// apiVersion. A rule with a kind that the image does not have therefore does not compile.
func documents(apiVersions map[string]string) cel.EnvOption {
	return cel.Lib(documentLib{apiVersions})
}

type documentLib struct{ apiVersions map[string]string }

func (l documentLib) CompileOptions() []cel.EnvOption {
	return []cel.EnvOption{
		cel.Macros(cel.GlobalMacro("document", 2, l.expand)),
		cel.Variable(documentConfig, cel.DynType),
		cel.Function(documentFunction,
			cel.Overload("chalkos_document", []*cel.Type{cel.DynType, cel.StringType, cel.StringType, cel.DynType}, cel.DynType,
				cel.FunctionBinding(lookupDocument))),
	}
}

func (documentLib) ProgramOptions() []cel.ProgramOption { return nil }

// expand replaces document(kind, name) with a lookup in config by the kind's apiVersion, the kind
// and the name.
func (l documentLib) expand(eh cel.MacroExprFactory, _ celast.Expr, args []celast.Expr) (celast.Expr, *common.Error) {
	kind, ok := stringLiteral(args[0])
	if !ok {
		return nil, eh.NewError(args[0].ID(), `document: the kind is a string literal, such as "VRF"`)
	}
	apiVersion, ok := l.apiVersions[kind]
	if !ok {
		return nil, eh.NewError(args[0].ID(), fmt.Sprintf("document: the image declares no kind %s; it declares %s", kind, strings.Join(slices.Sorted(maps.Keys(l.apiVersions)), ", ")))
	}
	return eh.NewCall(documentFunction, eh.NewIdent(documentConfig), eh.NewLiteral(types.String(apiVersion)), eh.NewLiteral(types.String(kind)), args[1]), nil
}

// stringLiteral returns the value of e if it is a string literal.
func stringLiteral(e celast.Expr) (string, bool) {
	if e.Kind() != celast.LiteralKind {
		return "", false
	}
	s, ok := e.AsLiteral().(types.String)
	return string(s), ok
}

// lookupDocument returns config[apiVersion][kind][name], or null if there is no such document. It
// also returns null if name is not a string, for example because a reference is null.
func lookupDocument(args ...ref.Val) ref.Val {
	v := args[0]
	for _, key := range args[1:] {
		if _, ok := key.(types.String); !ok {
			return types.NullValue
		}
		m, ok := v.(traits.Mapper)
		if !ok {
			return types.NullValue
		}
		if v, ok = m.Find(key); !ok {
			return types.NullValue
		}
	}
	return v
}

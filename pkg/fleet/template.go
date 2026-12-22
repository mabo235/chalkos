package fleet

import (
	"encoding/json"
	"fmt"
	"maps"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"cel.dev/cel-go/cel"
	"cel.dev/cel-go/common/types/ref"
	"google.golang.org/protobuf/types/known/structpb"

	"github.com/chalkos-dev/chalkos/pkg/config"
	"github.com/chalkos-dev/chalkos/pkg/schema"
)

// expression finds ${…} in a string value of a nodeTemplate. An expression cannot contain a }.
var expression = regexp.MustCompile(`\$\{([^}]*)\}`)

// nodeTemplate is a pool's nodeTemplate with its expressions compiled.
type nodeTemplate struct {
	docs []any
	// programs maps the source text of each expression to its compiled program.
	programs map[string]cel.Program
}

// compileTemplate compiles every expression in docs, a pool's parsed nodeTemplate. where names the
// pool in errors, such as "MachinePool workers".
func compileTemplate(where string, docs []any) (*nodeTemplate, error) {
	// machine is the Machine the documents are rendered for.
	env, err := cel.NewEnv(cel.Variable("machine", cel.MapType(cel.StringType, cel.DynType)))
	if err != nil {
		return nil, err
	}
	t := &nodeTemplate{docs: docs, programs: map[string]cel.Program{}}
	var walk func(path string, v any) error
	walk = func(path string, v any) error {
		switch v := v.(type) {
		case map[string]any:
			for _, k := range slices.Sorted(maps.Keys(v)) {
				if err := walk(path+"."+k, v[k]); err != nil {
					return err
				}
			}
		case []any:
			for i, e := range v {
				if err := walk(fmt.Sprintf("%s[%d]", path, i), e); err != nil {
					return err
				}
			}
		case string:
			for _, m := range expression.FindAllStringSubmatch(v, -1) {
				if _, ok := t.programs[m[1]]; ok {
					continue
				}
				ast, iss := env.Compile(m[1])
				if iss.Err() != nil {
					return fmt.Errorf("%s: %s: %w", where, path, iss.Err())
				}
				prg, err := env.Program(ast)
				if err != nil {
					return fmt.Errorf("%s: %s: %w", where, path, err)
				}
				t.programs[m[1]] = prg
			}
		}
		return nil
	}
	for i, d := range docs {
		if err := walk(fmt.Sprintf("nodeTemplate[%d]", i), d); err != nil {
			return nil, err
		}
	}
	return t, nil
}

// render renders the documents for machine. Keys, and values that are not strings, are copied
// unchanged.
func (t *nodeTemplate) render(machine map[string]any) ([]config.Document, error) {
	vars := map[string]any{"machine": machine}
	var walk func(path string, v any) (any, error)
	walk = func(path string, v any) (any, error) {
		switch v := v.(type) {
		case map[string]any:
			out := make(map[string]any, len(v))
			for _, k := range slices.Sorted(maps.Keys(v)) {
				r, err := walk(path+"."+k, v[k])
				if err != nil {
					return nil, err
				}
				out[k] = r
			}
			return out, nil
		case []any:
			out := make([]any, len(v))
			for i, e := range v {
				r, err := walk(fmt.Sprintf("%s[%d]", path, i), e)
				if err != nil {
					return nil, err
				}
				out[i] = r
			}
			return out, nil
		case string:
			return t.string(path, v, vars)
		}
		return schema.DeepCopy(v), nil
	}
	var docs []config.Document
	for i, d := range t.docs {
		path := fmt.Sprintf("nodeTemplate[%d]", i)
		r, err := walk(path, d)
		if err != nil {
			return nil, err
		}
		obj, ok := r.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("%s renders no object", path)
		}
		docs = append(docs, config.FromObject(obj))
	}
	return docs, nil
}

// string renders one string value. If the whole string is one expression, the result is that
// expression's value. Otherwise each expression is replaced by its value as text.
func (t *nodeTemplate) string(path, s string, vars map[string]any) (any, error) {
	matches := expression.FindAllStringSubmatchIndex(s, -1)
	if len(matches) == 0 {
		return s, nil
	}
	if len(matches) == 1 && matches[0][0] == 0 && matches[0][1] == len(s) {
		v, err := t.eval(path, s[matches[0][2]:matches[0][3]], vars)
		if err != nil {
			return nil, err
		}
		// Documents store numbers as json.Number, as config.Parse does.
		return schema.MapJSON(v, func(x any) any {
			if f, ok := x.(float64); ok {
				return json.Number(strconv.FormatFloat(f, 'f', -1, 64))
			}
			return x
		}), nil
	}
	var b strings.Builder
	last := 0
	for _, m := range matches {
		b.WriteString(s[last:m[0]])
		expr := s[m[2]:m[3]]
		v, err := t.eval(path, expr, vars)
		if err != nil {
			return nil, err
		}
		switch v := v.(type) {
		case string:
			b.WriteString(v)
		case bool:
			b.WriteString(strconv.FormatBool(v))
		case float64:
			if v != float64(int64(v)) {
				return nil, fmt.Errorf("%s: ${%s} is %v, which is no integer; text takes strings, integers and booleans", path, expr, v)
			}
			b.WriteString(strconv.FormatInt(int64(v), 10))
		default:
			return nil, fmt.Errorf("%s: ${%s} is %s; text takes strings, integers and booleans", path, expr, kindOf(v))
		}
		last = m[1]
	}
	b.WriteString(s[last:])
	return b.String(), nil
}

// kindOf returns the JSON kind of a value from eval that cannot be inserted into text.
func kindOf(v any) string {
	switch v.(type) {
	case nil:
		return "null"
	case []any:
		return "a list"
	case map[string]any:
		return "a map"
	}
	return fmt.Sprintf("a %T", v)
}

// eval evaluates one compiled expression to a JSON value: string, float64, bool, nil, []any or
// map[string]any.
func (t *nodeTemplate) eval(path, expr string, vars map[string]any) (any, error) {
	out, _, err := t.programs[expr].Eval(vars)
	if err != nil {
		return nil, fmt.Errorf("%s: ${%s}: %w", path, expr, err)
	}
	v, err := jsonValue(out)
	if err != nil {
		return nil, fmt.Errorf("%s: ${%s}: %w", path, expr, err)
	}
	return v, nil
}

// jsonValue converts a CEL value to the shapes of a decoded JSON value.
func jsonValue(v ref.Val) (any, error) {
	pb, err := v.ConvertToNative(reflect.TypeFor[*structpb.Value]())
	if err != nil {
		return nil, err
	}
	return pb.(*structpb.Value).AsInterface(), nil
}

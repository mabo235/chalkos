package materials

import (
	"fmt"
	"regexp"

	"cel.dev/cel-go/cel"
	"cel.dev/cel-go/common/types/ref"
)

// rolePattern finds the roles an expression names, as role.<name>.
var rolePattern = regexp.MustCompile(`\brole\.([A-Za-z_][A-Za-z0-9_]*)`)

// env is the CEL environment for the expressions of shares and leaves. node has the node's name and
// static addresses. role is true for each of the node's roles, and for coordinator when the node is
// a coordinator. It is false for any other role the expression mentions.
func env() (*cel.Env, error) {
	return cel.NewEnv(
		cel.Variable("node", cel.MapType(cel.StringType, cel.DynType)),
		cel.Variable("role", cel.MapType(cel.StringType, cel.BoolType)),
	)
}

// eval evaluates expr for the node. path says where expr stands, such as "shares[0].to", for
// errors.
func eval(e *cel.Env, path, expr string, n Node) (ref.Val, error) {
	ast, iss := e.Compile(expr)
	if iss.Err() != nil {
		return nil, fmt.Errorf("%s: %w", path, iss.Err())
	}
	prg, err := e.Program(ast)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	roles := map[string]bool{}
	for _, m := range rolePattern.FindAllStringSubmatch(expr, -1) {
		roles[m[1]] = false
	}
	roles["coordinator"] = n.Role.Coordinator
	for _, name := range n.Role.Names {
		roles[name] = true
	}
	addresses := n.Addresses
	if addresses == nil {
		addresses = []string{}
	}
	out, _, err := prg.Eval(map[string]any{
		"node": map[string]any{"name": n.Name, "addresses": addresses},
		"role": roles,
	})
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return out, nil
}

// evalBool evaluates expr to a bool.
func evalBool(e *cel.Env, path, expr string, n Node) (bool, error) {
	out, err := eval(e, path, expr, n)
	if err != nil {
		return false, err
	}
	b, ok := out.Value().(bool)
	if !ok {
		return false, fmt.Errorf("%s: %s is %s, not a bool", path, expr, out.Type().TypeName())
	}
	return b, nil
}

// evalString evaluates expr to a string.
func evalString(e *cel.Env, path, expr string, n Node) (string, error) {
	out, err := eval(e, path, expr, n)
	if err != nil {
		return "", err
	}
	s, ok := out.Value().(string)
	if !ok {
		return "", fmt.Errorf("%s: %s is %s, not a string", path, expr, out.Type().TypeName())
	}
	return s, nil
}

// evalStrings evaluates expr to a list of strings; an empty expr is the empty list.
func evalStrings(e *cel.Env, path, expr string, n Node) ([]string, error) {
	if expr == "" {
		return nil, nil
	}
	out, err := eval(e, path, expr, n)
	if err != nil {
		return nil, err
	}
	native, err := out.ConvertToNative(stringsType)
	if err != nil {
		return nil, fmt.Errorf("%s: %s is no list of strings: %w", path, expr, err)
	}
	return native.([]string), nil
}

// Package rules compiles the change rules that an image's schemas declare. They are CEL expressions
// on kinds and on fields. The package evaluates them against a node's config, the config it
// replaces and the node's facts. chalkd evaluates every rule, chalkctl only those that read no
// facts.
package rules

import (
	"cel.dev/cel-go/cel"
	"cel.dev/cel-go/common/env"
	"cel.dev/cel-go/common/overloads"
	"cel.dev/cel-go/common/types"
	"cel.dev/cel-go/ext"
)

// newEnv returns the environment in which rules compile. It has BaseEnvOptions, node of nodeType,
// and the given variables of type dyn. A rule's environment also gets self and oldSelf or documents
// and oldDocuments, with types from SchemaTypes.
func newEnv(variables ...string) (*cel.Env, error) {
	provider, err := newNodeProvider()
	if err != nil {
		return nil, err
	}
	opts := append(BaseEnvOptions(), cel.CustomTypeProvider(provider), cel.Variable("node", nodeType))
	for _, v := range variables {
		opts = append(opts, cel.Variable(v, cel.DynType))
	}
	return cel.NewCustomEnv(opts...)
}

// BaseEnvOptions returns the options for every CEL environment of chalkos:
//   - CEL's standard library without bytes(string)
//   - the lists, sets, strings and bindings extensions
//   - chalkos's Library
//   - chalkos's adapter for JSON values
//   - comparisons between int, uint and double
//   - cost model 0
//
// The types come from the environment's own provider.
func BaseEnvOptions() []cel.EnvOption {
	std := env.NewLibrarySubset().AddExcludedFunctions(
		env.NewFunction("bytes", &env.Overload{ID: overloads.StringToBytes}))
	return []cel.EnvOption{
		cel.StdLib(cel.StdLibSubset(std)),
		ext.Lists(),
		ext.Sets(),
		ext.Strings(),
		ext.Bindings(),
		Library(),
		cel.CustomTypeAdapter(adapter{}),
		cel.CrossTypeNumericComparisons(true),
		// cel-go 0.33 made cost model 1 the default. It estimates nested bindings and
		// comprehensions over config much higher. The rules were written against the estimates of
		// model 0.
		cel.CostModelVersion(0),
	}
}

// nodeType is the type of node, whose value comes from nodeOf. It has only name and the static
// addresses, and reading any other field fails the check.
var nodeType = types.NewObjectType("chalkos.Node")

var nodeFields = map[string]*types.Type{
	"name":      types.StringType,
	"addresses": types.NewListType(types.StringType),
}

// nodeProvider adds nodeType to the types of its Provider. As with SchemaTypes, the value stays a
// map, and evaluation selects from it by key.
type nodeProvider struct{ types.Provider }

func newNodeProvider() (nodeProvider, error) {
	reg, err := types.NewRegistry()
	return nodeProvider{reg}, err
}

func (p nodeProvider) FindStructType(name string) (*types.Type, bool) {
	if name == nodeType.TypeName() {
		return types.NewTypeTypeWithParam(nodeType), true
	}
	return p.Provider.FindStructType(name)
}

func (p nodeProvider) FindStructFieldNames(name string) ([]string, bool) {
	if name == nodeType.TypeName() {
		return []string{"addresses", "name"}, true
	}
	return p.Provider.FindStructFieldNames(name)
}

func (p nodeProvider) FindStructFieldType(name, field string) (*types.FieldType, bool) {
	if name == nodeType.TypeName() {
		t, ok := nodeFields[field]
		if !ok {
			return nil, false
		}
		return &types.FieldType{Type: t}, true
	}
	return p.Provider.FindStructFieldType(name, field)
}

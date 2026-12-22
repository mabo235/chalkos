package deliver

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/chalkos-dev/chalkos/pkg/sdk"
)

// FixedAcross checks the fields that must be the same on every node of a cluster. It refuses the
// config that the cluster files give the node name if it differs from the config of one of the
// nodes in others, and names the first such node. See disagreement for how two nodes are compared.
// The warnings are those of the comparisons up to the refusal. Without cluster files, NodeNames is
// empty and there is nothing to compare.
func (c *Cluster) FixedAcross(ct sdk.Contract, name string, others []string) ([]string, error) {
	var warnings []string
	for _, other := range others {
		w, err := c.disagreement(ct, name, other)
		if w != "" {
			warnings = append(warnings, w)
		}
		if err != nil {
			return warnings, err
		}
	}
	return warnings, nil
}

// disagreement compares the configs that the cluster files give the nodes name and other. It
// returns an error if they differ in a field that must be the same on every node of a cluster, as
// marked by either node's image. The error names every such field once.
//
// The config of name takes the marks and defaults of ct, the contract it is checked against. The
// config of other takes those of its image in the cluster files. If that image's contract cannot be
// read, both use ct, and the warning names other, because its image may mark a field that ct does
// not.
//
// A node always agrees with itself. A node whose config cannot be read is not compared either,
// because each command that reads its config refuses it.
func (c *Cluster) disagreement(ct sdk.Contract, name, other string) (warning string, err error) {
	if other == name {
		return "", nil
	}
	docs, err := c.Documents(name)
	if err != nil {
		return "", err
	}
	theirs, err := c.Documents(other)
	if err != nil {
		return "", nil
	}
	oct, err := c.ImageContract(other)
	if err != nil {
		warning = fmt.Sprintf("the image of node %s cannot be read, so chalkctl compared node %s with it only on the fields %s's image marks: %s", other, name, name, err)
		oct = ct
	}
	changes, err := sdk.FixedChangesBetween(oct, ct, theirs, docs)
	if err != nil {
		return warning, fmt.Errorf("the nodes %s and %s: %w", name, other, err)
	}
	if len(changes) == 0 {
		return warning, nil
	}
	fields := make([]string, len(changes))
	for i, ch := range changes {
		fields[i] = fmt.Sprintf("%s %s: %s is %s on %s and %s on %s", ch.Kind, ch.Name, ch.Path, valueText(ch.New), name, valueText(ch.Old), other)
	}
	return warning, fmt.Errorf("the nodes %s and %s disagree on fields every node of the cluster holds alike: %s; give every node of the cluster the same value", name, other, strings.Join(fields, "; "))
}

// valueText returns a config value as JSON, or "unset" if there is none.
func valueText(v any) string {
	if v == nil {
		return "unset"
	}
	data, err := json.Marshal(v)
	if err != nil {
		return fmt.Sprint(v)
	}
	return string(data)
}

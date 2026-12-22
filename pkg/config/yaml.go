package config

import (
	"encoding/json"
	"io"
	"strconv"
	"strings"

	"go.yaml.in/yaml/v4"

	"github.com/chalkos-dev/chalkos/pkg/schema"
)

// DumpYAML writes the decoded JSON values to w as YAML documents separated by ---, formatted like
// kubectl's output: two-space indents, sequences indented under their key and no line wrapping.
// Each json.Number is written as its exact number.
func DumpYAML(w io.Writer, values ...any) error {
	dumper, err := yaml.NewDumper(w, yaml.WithV3Defaults(), yaml.WithIndent(2), yaml.WithLineWidth(-1))
	if err != nil {
		return err
	}
	for _, v := range values {
		if err := dumper.Dump(yamlValue(v)); err != nil {
			return err
		}
	}
	return dumper.Close()
}

// yamlValue returns v with each json.Number replaced by a YAML number node that reads back as
// exactly the same number.
func yamlValue(v any) any {
	return schema.MapJSON(v, func(v any) any {
		n, ok := v.(json.Number)
		switch {
		case !ok:
			return v
		case !strings.ContainsAny(string(n), ".eE"):
			return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!int", Value: string(n)}
		}
		return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!float", Value: yamlFloat(string(n))}
	})
}

// yamlFloat rewrites a JSON number with an exponent so that it has a point and a signed exponent.
// YAML 1.1 would otherwise read it as a string. For example, 1e3 becomes 1000.0 and 1E-7 becomes
// 1.0e-07. A number without an exponent stays as written.
func yamlFloat(s string) string {
	if !strings.ContainsAny(s, "eE") {
		return s
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return s
	}
	out := strconv.FormatFloat(f, 'g', -1, 64)
	if strings.Contains(out, ".") {
		return out
	}
	if mant, exp, ok := strings.Cut(out, "e"); ok {
		return mant + ".0e" + exp
	}
	return out + ".0"
}

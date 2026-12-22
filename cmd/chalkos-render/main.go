// Command chalkos-render renders chalkd's built-in outputs and those of chalkosLib.render's
// helpers. It also checks the files of outputs and runs the validators of chalkosLib.validate.jq.
//
// chalkd runs it in the sandbox of an output or a validator, with this JSON on standard input:
//
//	{"node": {"name": …}, "documents": {"<Kind>": [<document>, …]}}
//
// A renderer writes into $OUT, the only path it may write to. A check reads the files there.
package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"text/template"
	"text/template/parse"

	"github.com/chalkos-dev/chalkos/pkg/jsonfile"
	networkdoutput "github.com/chalkos-dev/chalkos/pkg/outputs/networkd"
	outputrender "github.com/chalkos-dev/chalkos/pkg/outputs/render"
	"github.com/chalkos-dev/chalkos/pkg/refusals"
)

const usage = `usage: chalkos-render template TEMPLATE FILE
       chalkos-render jq JQ PROGRAM FILE
       chalkos-render documents KIND...
       chalkos-render networkd SCHEMAS
       chalkos-render validate-jq JQ PROGRAM validate NAME
       chalkos-render check run COMMAND ARG...
       chalkos-render check each GLOB COMMAND ARG...
       chalkos-render check chrony CHRONYD

Each renderer reads the output's input on standard input and writes into $OUT; a config it
refuses it prints as {"refusals": [...]} on standard output, and fails. jq runs the jq program
JQ PROGRAM on the input and writes what it prints, raw for a string, to $OUT/FILE. validate-jq
prints what the jq program makes of the input as the validator's report on standard output. Each
check reads the files in $OUT and fails when it refuses them: run runs the command once, and each
once for every file of $OUT that GLOB matches, with $OUT in the arguments replaced by the
directory and $FILE by the file.`

// main prints every error on standard error, which only goes to the journal because it can contain
// parts of the documents. A refused config, a *refusals.Error, is also printed on standard output
// as a report for chalkd. Either fails the renderer, and so a build that runs it. A validator
// prints its report itself. On an error it prints no report, and chalkd reports the exit status.
func main() {
	args := os.Args[1:]
	if err := run(args, os.Stdin, os.Stdout, os.Getenv("OUT")); err != nil {
		if r, ok := errors.AsType[*refusals.Error](err); ok {
			printRefusal(os.Stdout, r)
		}
		fmt.Fprintln(os.Stderr, "chalkos-render: "+err.Error())
		if errors.Is(err, errUsage) {
			fmt.Fprintln(os.Stderr, usage)
		}
		os.Exit(1)
	}
}

// errUsage is returned for an unknown command line; main then prints the usage.
var errUsage = errors.New("unknown command line")

// run runs the command line args on stdin. A renderer writes into out, the output's directory, and
// returns a *refusals.Error for a config it refuses. A validator prints its report on stdout.
func run(args []string, stdin io.Reader, stdout io.Writer, out string) error {
	if len(args) == 0 {
		return errUsage
	}
	if args[0] == "validate-jq" {
		// chalkd runs a validator as <program> validate <name>.
		if len(args) != 5 || args[3] != "validate" {
			return errUsage
		}
		return runJQ(args[1], "--compact-output", args[2], stdin, stdout)
	}
	if out == "" {
		return errors.New("$OUT names no directory to write")
	}
	switch {
	case args[0] == "jq" && len(args) == 4:
		return renderJQ(args[1], args[2], args[3], stdin, out)
	case args[0] == "check":
		return check(args[1:], out)
	}
	in, err := readInput(stdin)
	if err != nil {
		return err
	}
	switch {
	case args[0] == "template" && len(args) == 3:
		return renderTemplate(args[1], args[2], in, out)
	case args[0] == "documents" && len(args) > 1:
		return writeDocuments(args[1:], in, out)
	case args[0] == "networkd" && len(args) == 2:
		units, err := networkdoutput.Render(args[1], documents(in))
		if err != nil {
			return err
		}
		return units.Write(out)
	}
	return errUsage
}

// readInput reads the input and keeps numbers exactly as the documents have them.
func readInput(r io.Reader) (map[string]any, error) {
	data, err := io.ReadAll(r)
	if err != nil {
		return nil, fmt.Errorf("read the input: %w", err)
	}
	var in map[string]any
	if err := jsonfile.DecodeExact(data, &in); err != nil {
		return nil, fmt.Errorf("read the input: %w", err)
	}
	return in, nil
}

// documents returns the input's documents by kind.
func documents(in map[string]any) map[string]any {
	byKind, _ := in["documents"].(map[string]any)
	return byKind
}

// funcs are the functions a template has in addition to text/template's own.
var funcs = template.FuncMap{
	// join joins the printed values of a list with sep.
	"join": func(sep string, list []any) string {
		parts := make([]string, len(list))
		for i, v := range list {
			parts[i] = fmt.Sprint(v)
		}
		return strings.Join(parts, sep)
	},
	// quote returns a value as a double-quoted string with Go's escapes.
	"quote": func(v any) string { return strconv.Quote(fmt.Sprint(v)) },
	// json returns a value as JSON.
	"json": func(v any) (string, error) {
		b, err := json.Marshal(v)
		return string(b), err
	},
	// nilEmpty returns v, or an empty string if v is nil. printNilEmpty adds it to every action
	// that prints.
	"nilEmpty": func(v any) any {
		if v == nil {
			return ""
		}
		return v
	},
	// default returns v, or d if v is missing, null, empty or false.
	"default": func(d, v any) any {
		if empty(v) {
			return d
		}
		return v
	},
	// refuse stops the template and refuses the field at path of the document kind/name. chalkd
	// reports the refusal like one from a rule.
	"refuse": func(kind, name, path, message string) (string, error) {
		return "", refusals.Errorf(kind, name, path, "%s", message)
	},
}

func empty(v any) bool {
	if v == nil {
		return true
	}
	r := reflect.ValueOf(v)
	switch r.Kind() {
	case reflect.String, reflect.Slice, reflect.Map:
		return r.Len() == 0
	case reflect.Bool:
		return !r.Bool()
	}
	return false
}

// renderTemplate executes the template at path on in and writes the result to out/file. A key that
// is missing from the documents or null is nil: it prints as nothing, and default replaces it.
// Reading a key below a missing one fails the template.
func renderTemplate(path, file string, in map[string]any, out string) error {
	text, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	tmpl, err := template.New(filepath.Base(path)).Funcs(funcs).Option("missingkey=zero").Parse(string(text))
	if err != nil {
		return err
	}
	for _, t := range tmpl.Templates() {
		if t.Tree != nil {
			printNilEmpty(t.Tree.Root)
		}
	}
	var buf bytes.Buffer
	if err := tmpl.Execute(&buf, in); err != nil {
		return err
	}
	return writeFile(out, file, buf.Bytes())
}

// printNilEmpty adds nilEmpty to the end of every action below n that prints, because text/template
// prints nil as "<no value>".
func printNilEmpty(n parse.Node) {
	switch n := n.(type) {
	case *parse.ListNode:
		if n == nil {
			return
		}
		for _, c := range n.Nodes {
			printNilEmpty(c)
		}
	case *parse.ActionNode:
		// An action that declares a variable prints nothing.
		if len(n.Pipe.Decl) == 0 {
			n.Pipe.Cmds = append(n.Pipe.Cmds, &parse.CommandNode{
				NodeType: parse.NodeCommand,
				Pos:      n.Pos,
				Args:     []parse.Node{parse.NewIdentifier("nilEmpty").SetPos(n.Pos)},
			})
		}
	case *parse.IfNode:
		printNilEmpty(n.List)
		printNilEmpty(n.ElseList)
	case *parse.RangeNode:
		printNilEmpty(n.List)
		printNilEmpty(n.ElseList)
	case *parse.WithNode:
		printNilEmpty(n.List)
		printNilEmpty(n.ElseList)
	}
}

// writeDocuments writes each document of the given kinds to out/<Kind>/<name>.json.
func writeDocuments(kinds []string, in map[string]any, out string) error {
	byKind := documents(in)
	for _, kind := range kinds {
		docs, ok := byKind[kind].([]any)
		if !ok {
			return fmt.Errorf("the output's inputs hold no kind %s", kind)
		}
		for _, d := range docs {
			obj, _ := d.(map[string]any)
			name, err := outputrender.DocumentName(kind, obj)
			if err != nil {
				return err
			}
			if err := writeJSON(out, filepath.Join(kind, name+".json"), obj); err != nil {
				return err
			}
		}
	}
	return nil
}

// writeJSON writes v as indented JSON to the file rel below out.
func writeJSON(out, rel string, v any) error {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return writeFile(out, rel, append(data, '\n'))
}

// writeFile writes data to out/rel, which must stay below out.
func writeFile(out, rel string, data []byte) error {
	if !filepath.IsLocal(rel) {
		return fmt.Errorf("%q is no file name below $OUT", rel)
	}
	path := filepath.Join(out, rel)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return os.WriteFile(path, data, 0o644)
}

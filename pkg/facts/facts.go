// Package facts loads the node state that change rules read as facts.<name>. A fact is the JSON
// content of a file, or the JSON that a program from the image's store prints. Programs run in a
// sandbox. The image declares its facts in /etc/chalkos/facts.json.
package facts

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"maps"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/chalkos-dev/chalkos/pkg/command"
	"github.com/chalkos-dev/chalkos/pkg/hook/runner"
	"github.com/chalkos-dev/chalkos/pkg/jsonfile"
)

const (
	// FallbackSecret is the input for a command that needs the fallback secret delivered with the
	// config. It is the only input.
	FallbackSecret = "fallbackSecret"
	// Timeout limits a command. A delivery has the config lock while it waits for its facts.
	Timeout = 30 * time.Second
)

// Definition is a fact in facts.json. It is either a file, with the fields to keep, or a command
// with its inputs.
type Definition struct {
	File string `json:"file,omitempty"`
	// Fields are the keys to keep from the file's JSON object. Rules and their messages then cannot
	// see the rest of the file, such as the private keys next to a share's kind. If it is empty,
	// everything is kept.
	Fields []string `json:"fields,omitempty"`
	// HashOthers also keeps the other keys, but with the SHA-256 of their values. A rule can then
	// see that the keys of a share changed without seeing the keys.
	HashOthers bool     `json:"hashOthers,omitempty"`
	Command    []string `json:"command,omitempty"`
	Inputs     []string `json:"inputs,omitempty"`
}

// Read reads the image's facts.json and refuses a fact that chalkd could not load. If the file is
// missing, the image has no facts.
func Read(path string) (map[string]Definition, error) {
	return jsonfile.ReadDefs(path, "fact", check)
}

// Parse is like Read for data that is already loaded, such as the facts.json of an image that is
// not running. path is used in errors.
func Parse(path string, data []byte) (map[string]Definition, error) {
	return jsonfile.ParseDefs(path, data, "fact", check)
}

func check(_ string, d Definition) error { return d.Check() }

// Check returns an error unless the fact is either a file or a command from the image's store. Only
// a command can have inputs, and only a file can have fields or hash them.
func (d Definition) Check() error {
	switch {
	case (d.File == "") == (len(d.Command) == 0):
		return errors.New("it has either a file or a command")
	case len(d.Command) > 0 && (len(d.Fields) > 0 || d.HashOthers):
		return errors.New("only a file keeps fields or hashes them")
	case d.File != "" && len(d.Inputs) > 0:
		return errors.New("only a command takes inputs")
	case len(d.Command) > 0 && !command.InStore(d.Command[0]):
		return fmt.Errorf("the command %q is no program of the image's store", strings.Join(d.Command, " "))
	}
	for _, in := range d.Inputs {
		if in != FallbackSecret {
			return fmt.Errorf("there is no input %q; the inputs are %s", in, FallbackSecret)
		}
	}
	return nil
}

// Runner runs a command fact's program with stdin and returns its output. More than limit bytes of
// output is an error. Standard error is written to stderr as it arrives. The program is stopped
// when ctx ends.
type Runner interface {
	Run(ctx context.Context, c Command, stdin []byte, limit int, stderr io.Writer) ([]byte, error)
}

// Command is a command fact to run: the fact's name and its program with arguments. If Secret is
// set, it reads the fallback secret, and a sandbox must give it what it needs to test the secret.
type Command struct {
	Name   string
	Argv   []string
	Secret bool
}

// Loader loads the facts of one delivery. It loads each fact once, when a rule first reads it.
// Loaders made with For share the results, so a file is read once per delivery and a command runs
// once for each input. A Loader is not safe for concurrent use. chalkd uses it from one goroutine
// at a time, under the config lock.
type Loader struct {
	Definitions map[string]Definition
	Run         Runner
	// Input is passed to every command on standard input. It has config and oldConfig in the form
	// that rules see. Inputs are passed too, but only to commands that declare them.
	Input  map[string]any
	Inputs map[string]any
	// Install makes every fact null, for an install in place. The node has no state yet. Files left
	// by an earlier failed attempt, such as a storage.json, are not the node's.
	Install bool
	// Timeout limits each command. The default is the constant Timeout.
	Timeout time.Duration
	// Journal returns a function that logs the lines a command writes to standard error, with the
	// fact's fields. The default sends them to the journal as chalkos-fact. Tests replace it.
	Journal func(fields map[string]string) func(runner.Line)

	ctx context.Context
	// loaded has the facts by name for this loader's rules, including overrides. shared has the
	// delivery's files and command results, by fact and input.
	loaded map[string]loaded
	shared map[string]loaded
}

type loaded struct {
	value any
	err   error
}

// NewLoader returns a loader for one delivery. Its commands run with ctx.
func NewLoader(ctx context.Context, defs map[string]Definition, run Runner) *Loader {
	return &Loader{Definitions: defs, Run: run, ctx: ctx, loaded: map[string]loaded{}, shared: map[string]loaded{}}
}

// For returns a loader for the same delivery whose commands read another input, for example to
// check a different config set. It shares the facts that l has loaded, but not its overrides.
func (l *Loader) For(input map[string]any) *Loader {
	other := *l
	other.Input, other.loaded = input, map[string]loaded{}
	return &other
}

// Override sets the value of a fact for this loader, whatever the image declares. It is used, for
// example, to check a config against storage that does not exist yet.
func (l *Loader) Override(name string, v any) {
	l.loaded[name] = loaded{value: v}
}

// Fact returns the value of the fact name. It is null if the image does not declare the fact. The
// build refuses a rule that reads such a fact.
func (l *Loader) Fact(name string) (any, error) {
	if f, ok := l.loaded[name]; ok {
		return f.value, f.err
	}
	v, err := l.load(name)
	l.loaded[name] = loaded{value: v, err: err}
	return v, err
}

func (l *Loader) load(name string) (any, error) {
	def, ok := l.Definitions[name]
	if !ok || l.Install {
		return nil, nil
	}
	key := "file " + name
	var stdin []byte
	if def.File == "" {
		var err error
		if stdin, err = l.stdin(def); err != nil {
			return nil, err
		}
		key = "command " + name + "\x00" + string(stdin)
	}
	if f, ok := l.shared[key]; ok {
		return f.value, f.err
	}
	var v any
	var err error
	if def.File != "" {
		v, err = readFile(def.File, def.Fields, def.HashOthers)
	} else {
		v, err = l.command(name, def, stdin)
	}
	l.shared[key] = loaded{value: v, err: err}
	return v, err
}

// readFile returns the JSON content of a file, or null if the file is missing. If fields are given,
// only those keys of the object are kept. With hashOthers, the other keys are kept with the hashes
// of their values.
func readFile(path string, fields []string, hashOthers bool) (any, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var v any
	if err := jsonfile.DecodeExact(data, &v); err != nil {
		return nil, fmt.Errorf("%s is not JSON", path)
	}
	if len(fields) == 0 && !hashOthers {
		return v, nil
	}
	obj, ok := v.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("%s holds no JSON object to keep fields of", path)
	}
	kept := map[string]any{}
	for k, fv := range obj {
		switch {
		case slices.Contains(fields, k):
			kept[k] = fv
		case hashOthers:
			kept[k] = hashOf(fv)
		}
	}
	return kept, nil
}

// hashOf returns the hex SHA-256 of a value. A string is hashed as it is, any other value as its
// JSON. A Secret's values are hashed the same way.
func hashOf(v any) string {
	s, isString := v.(string)
	if !isString {
		b, _ := json.Marshal(v)
		s = string(b)
	}
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// stdin returns the input for a command fact: the config and the inputs it declares.
func (l *Loader) stdin(def Definition) ([]byte, error) {
	input := map[string]any{}
	maps.Copy(input, l.Input)
	for _, name := range def.Inputs {
		if v, ok := l.Inputs[name]; ok {
			input[name] = v
		}
	}
	return json.Marshal(input)
}

// command runs the program of the command fact name with stdin.
//
// A program can print the config it reads, so its output must not appear in the error. Its standard
// error goes to the journal line by line, with SYSLOG_IDENTIFIER=chalkos-fact and the field
// CHALKOS_FACT. If the output is not valid JSON, the reason also goes to the journal only.
//
// Clients with the reader role can read the journal. If a program reads an input such as the
// fallback secret, only the length of its standard error is logged.
func (l *Loader) command(name string, def Definition, stdin []byte) (any, error) {
	argv := def.Command
	if len(argv) == 0 {
		return nil, errors.New("the fact names no command")
	}
	timeout := l.Timeout
	if timeout == 0 {
		timeout = Timeout
	}
	parent := l.ctx
	if parent == nil {
		parent = context.Background()
	}
	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()
	counted := &counter{}
	var stderr io.WriteCloser = counted
	if len(def.Inputs) == 0 {
		stderr = &runner.Lines{Emit: l.journal(map[string]string{"CHALKOS_FACT": name})}
	}
	out, err := l.Run.Run(ctx, Command{Name: name, Argv: argv, Secret: slices.Contains(def.Inputs, FallbackSecret)}, stdin, command.MaxOutput, stderr)
	stderr.Close()
	if len(def.Inputs) > 0 && counted.n > 0 {
		status := ""
		if failed, ok := errors.AsType[*command.Error](err); ok {
			status = " failed (" + failed.Status + ") and"
		}
		log.Printf("fact %s: %s%s wrote %d bytes to standard error, which chalkd does not log, since the program reads %s", name, argv[0], status, counted.n, strings.Join(def.Inputs, ", "))
	}
	switch {
	case ctx.Err() == context.DeadlineExceeded:
		return nil, fmt.Errorf("%s did not finish within %s", argv[0], timeout)
	case err != nil:
		if failed, ok := errors.AsType[*command.Error](err); ok && len(def.Inputs) == 0 {
			log.Printf("fact %s: %s failed (%s); journalctl CHALKOS_FACT=%s shows what it wrote to standard error", name, argv[0], failed.Status, name)
		}
		return nil, err
	case len(out) > command.MaxOutput:
		return nil, fmt.Errorf("%s printed more than %d bytes", argv[0], command.MaxOutput)
	}
	var v any
	if err := jsonfile.DecodeExact(out, &v); err != nil {
		log.Printf("fact %s: %s printed no JSON: %v", name, argv[0], err)
		return nil, fmt.Errorf("%s printed no JSON; see the node's journal", argv[0])
	}
	return v, nil
}

// journal returns the function that logs a command fact's lines.
func (l *Loader) journal(fields map[string]string) func(runner.Line) {
	if l.Journal != nil {
		return l.Journal(fields)
	}
	return (&runner.Journal{Identifier: "chalkos-fact", Fields: fields}).Emit
}

// counter counts the bytes written to it.
type counter struct{ n int }

func (c *counter) Write(p []byte) (int, error) {
	c.n += len(p)
	return len(p), nil
}

func (c *counter) Close() error { return nil }

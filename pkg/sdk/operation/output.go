package operation

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"text/tabwriter"

	"github.com/chalkos-dev/chalkos/pkg/atomicfile"
	"github.com/chalkos-dev/chalkos/pkg/orchestration"
)

// Sink receives an operation's outputs.
type Sink interface {
	// Write writes the output o. text is its value, rendered for o's type. where tells the trail
	// where the output went, such as a path. If it is empty, no trail line is added. failed is set
	// for the text of a step that failed. A sink should write that only where a person reads it
	// straight away.
	Write(o orchestration.Output, text string, failed bool) (where string, err error)
}

// Files is the Sink of chalkctl run. An output goes to its path in Paths, where "-" means Out.
// Without one it goes to the default path of the output's file, or else to Out. An existing file is
// replaced only with Overwrite.
type Files struct {
	Paths     map[string]string
	Overwrite bool
	Out       io.Writer
	// Written, when set, receives the absolute path of each output written to a file, by output
	// name.
	Written map[string]string
}

// Write writes the output's text to its file or to Out. The text of a failed step only goes to Out.
func (f Files) Write(o orchestration.Output, text string, failed bool) (string, error) {
	path := f.path(o)
	if path == "-" {
		_, err := fmt.Fprint(f.Out, text)
		return "", err
	}
	if failed {
		return "", nil
	}
	m, err := o.FileMode()
	if err != nil {
		return "", err
	}
	mode := fs.FileMode(m)
	// WriteNew fails if the file exists, even if another run created it a moment ago.
	write := atomicfile.WriteNew
	if f.Overwrite {
		write = atomicfile.WriteFile
	} else if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return "", err
	}
	if err := write(path, []byte(text), mode); errors.Is(err, fs.ErrExist) {
		return "", fmt.Errorf("%s exists; pass --overwrite or --%s <another path>", path, orchestration.FlagName(o.Name))
	} else if err != nil {
		return "", err
	}
	if f.Written != nil {
		abs, err := filepath.Abs(path)
		if err != nil {
			return "", err
		}
		f.Written[o.Name] = abs
	}
	return fmt.Sprintf("%s (mode %04o)", path, mode), nil
}

// path returns where the output o goes: its path in Paths, or else its file's default path, or else
// "-" for Out.
func (f Files) path(o orchestration.Output) string {
	if p := f.Paths[o.Name]; p != "" {
		return p
	}
	if o.File != nil {
		return o.File.Default
	}
	return "-"
}

// printed reports whether o is a text output that Files writes to Out. The messages of the hooks
// are then visible there and need not be in the trail.
func (x *run) printed(o orchestration.Output) bool {
	f, ok := x.Sink.(Files)
	return ok && o.Type == orchestration.OutputText && f.path(o) == "-"
}

// output renders the step's value for the output o and passes it to the sink. The trail only
// records where it went, so a credential never reaches it.
func (x *run) output(o orchestration.Output, v stepValue) error {
	var text string
	switch o.Type {
	case orchestration.OutputTable:
		var columns []string
		if h, ok := v.(hookValue); ok {
			columns = h.columns
		}
		t, err := table(v.data(), columns)
		if err != nil {
			return fmt.Errorf("output %s: %w", o.Name, err)
		}
		text = t
	case orchestration.OutputJSON:
		data, err := json.MarshalIndent(v.data(), "", "  ")
		if err != nil {
			return err
		}
		text = string(data) + "\n"
	default:
		text = textOf(v)
	}
	where, err := x.Sink.Write(o, text, false)
	if err != nil {
		return err
	}
	if where != "" {
		x.trail("wrote %s", where)
	}
	return nil
}

// textOf returns the step's text for a text output, ending in a newline unless it is empty.
func textOf(v stepValue) string {
	text := v.text()
	if text != "" && !strings.HasSuffix(text, "\n") {
		text += "\n"
	}
	return text
}

// table formats v as aligned columns with upper-case headings. v is a list of objects, or an object
// whose only value is such a list, as in a hook's facts. The columns are the keys of the rows.
// Those in order come first, in that order. The others follow, sorted.
func table(v any, order []string) (string, error) {
	if m, ok := v.(map[string]any); ok && len(m) == 1 {
		for _, inner := range m {
			v = inner
		}
	}
	rows, ok := v.([]any)
	if !ok {
		return "", errors.New("a table is a list of objects, or an object of one")
	}
	keys := map[string]bool{}
	for _, r := range rows {
		obj, ok := r.(map[string]any)
		if !ok {
			return "", errors.New("a table's rows are objects")
		}
		for k := range obj {
			keys[k] = true
		}
	}
	var columns []string
	for _, k := range order {
		if keys[k] {
			columns = append(columns, k)
			delete(keys, k)
		}
	}
	columns = append(columns, slices.Sorted(maps.Keys(keys))...)
	var b strings.Builder
	w := tabwriter.NewWriter(&b, 0, 0, 2, ' ', 0)
	var head []string
	for _, c := range columns {
		head = append(head, strings.ToUpper(c))
	}
	fmt.Fprintln(w, strings.Join(head, "\t"))
	for _, r := range rows {
		var cells []string
		for _, c := range columns {
			cells = append(cells, cell(r.(map[string]any)[c]))
		}
		fmt.Fprintln(w, strings.Join(cells, "\t"))
	}
	if err := w.Flush(); err != nil {
		return "", err
	}
	return b.String(), nil
}

// cell formats a value for a table: a string as it is, null as empty, anything else as JSON.
func cell(v any) string {
	switch v := v.(type) {
	case nil:
		return ""
	case string:
		return v
	}
	data, err := json.Marshal(v)
	if err != nil {
		return fmt.Sprint(v)
	}
	return string(data)
}

// Package runner runs hook programs as transient systemd units, with one process per call. Each
// line that a program writes to standard error becomes a journal entry of its call as soon as it
// arrives.
package runner

import (
	"bytes"
	"encoding/json"
	"slices"
	"strings"
	"sync"
	"unicode/utf8"
)

// MaxLine is the maximum length of a logged line in bytes. A longer line is cut.
const MaxLine = 4096

// maxPending is how many bytes of a line Lines reads. A JSON line up to this length is decoded as a
// whole before its message and fields are cut.
const maxPending = 64 << 10

// TailLines is the number of a call's last lines in RunResponse.log_tail.
const TailLines = 20

// Line is a log line of a hook with its syslog priority, message and fields.
type Line struct {
	Priority int
	Message  string
	Fields   map[string]string
}

// Cut returns s as valid UTF-8, with invalid bytes replaced by U+FFFD. If it is longer than MaxLine
// bytes, it is cut there, never inside a character, and " [cut]" is added.
func Cut(s string) string {
	s = strings.ToValidUTF8(s, "\uFFFD")
	if len(s) <= MaxLine {
		return s
	}
	i := MaxLine
	for !utf8.RuneStart(s[i]) {
		i--
	}
	return s[:i] + " [cut]"
}

// Lines is an io.Writer that splits the output of a hook or a command fact's program into lines. It
// parses each line and passes it to Emit as soon as it is complete. Close emits a last line without
// a newline.
type Lines struct {
	Emit func(Line)

	mu sync.Mutex
	// pending is the incomplete line. It can be one byte longer than maxPending, so that Cut can
	// see that the line is too long.
	pending []byte
}

func (l *Lines) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for rest := p; len(rest) > 0; {
		chunk, after, newline := bytes.Cut(rest, []byte{'\n'})
		room := max(maxPending+1-len(l.pending), 0)
		l.pending = append(l.pending, chunk[:min(len(chunk), room)]...)
		if !newline {
			break
		}
		l.flush()
		rest = after
	}
	return len(p), nil
}

// Close emits the rest of the output if it does not end with a newline.
func (l *Lines) Close() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.pending) > 0 {
		l.flush()
	}
	return nil
}

func (l *Lines) flush() {
	line := parseLine(string(l.pending))
	l.pending = l.pending[:0]
	l.Emit(line)
}

// parseLine parses a line into its priority, message and fields, each cut at MaxLine. For a line
// from slog's JSON handler, the level gives the priority, msg is the message and the other
// attributes become journal fields. Any other line is a message with priority 6 (info).
func parseLine(s string) Line {
	var v any
	dec := json.NewDecoder(strings.NewReader(s))
	dec.UseNumber()
	if err := dec.Decode(&v); err != nil || dec.More() {
		return Line{Priority: 6, Message: Cut(s)}
	}
	m, ok := v.(map[string]any)
	msg, isMsg := m["msg"].(string)
	if !ok || !isMsg {
		return Line{Priority: 6, Message: Cut(s)}
	}
	line := Line{Priority: 6, Message: Cut(msg), Fields: map[string]string{}}
	if level, ok := m["level"].(string); ok {
		switch {
		case strings.HasPrefix(level, "ERROR"):
			line.Priority = 3
		case strings.HasPrefix(level, "WARN"):
			line.Priority = 4
		case strings.HasPrefix(level, "DEBUG"):
			line.Priority = 7
		}
	}
	for k, v := range m {
		switch k {
		case "level", "msg", "time":
			continue
		}
		value, ok := v.(string)
		if !ok {
			value = encode(v)
		}
		line.Fields[fieldName(k)] = Cut(value)
	}
	return line
}

// encode returns v as compact JSON without HTML escaping.
func encode(v any) string {
	var b strings.Builder
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	enc.Encode(v)
	return strings.TrimSuffix(b.String(), "\n")
}

// reservedFields are journal fields that a hook's attributes must not set, and reservedPrefixes are
// prefixes of such fields. They belong to the journal or are chalkd's fields for the call.
var (
	reservedFields   = []string{"MESSAGE", "MESSAGE_ID", "PRIORITY", "ERRNO", "DOCUMENTATION", "TID", "UNIT", "USER_UNIT", "INVOCATION_ID", "USER_INVOCATION_ID"}
	reservedPrefixes = []string{"SYSLOG_", "CODE_", "CHALKOS_", "OBJECT_", "COREDUMP_"}
)

// fieldName converts an attribute's name to a journal field. It is in upper case, with _ for all
// characters except A-Z, 0-9 and _. A leading _ or digit gets the prefix X, because the journal
// refuses such names or reserves them. A name that the journal or chalkd uses gets the prefix X_,
// so that a hook cannot forge it.
func fieldName(k string) string {
	b := []byte(strings.ToUpper(k))
	for i, c := range b {
		if !(c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_') {
			b[i] = '_'
		}
	}
	name := string(b)
	switch {
	case len(b) == 0 || b[0] == '_' || b[0] >= '0' && b[0] <= '9':
		return "X" + name
	case slices.Contains(reservedFields, name), slices.ContainsFunc(reservedPrefixes, func(p string) bool { return strings.HasPrefix(name, p) }):
		return "X_" + name
	}
	return name
}

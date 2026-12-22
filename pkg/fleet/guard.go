package fleet

import (
	"bytes"
	"fmt"
	"strconv"
	"strings"
)

// FormatVersion is the version of the cluster file format that this chalkctl reads. The guard names
// it.
const FormatVersion = 1

// guardDirective starts the guard line.
const guardDirective = "%CHALKOS"

// Guard is the line a cluster file may start with, followed by ---. kubectl and the Go YAML parsers
// refuse the unknown directive, so kubectl does not apply any object from the file. chalkctl strips
// the line.
var Guard = guardDirective + " " + strconv.Itoa(FormatVersion)

// StripGuard blanks the guard in a cluster file and reports whether there was one. Blanking keeps
// the line numbers in parse errors correct. The guard must be the first line that is neither blank
// nor a comment, and --- must follow it. StripGuard refuses a guard of a newer format and %CHALKOS
// on any other line.
func StripGuard(data []byte) ([]byte, bool, error) {
	lines := bytes.SplitAfter(data, []byte("\n"))
	guard := -1
	// started is true from the first line that is neither blank nor a comment. followed is true
	// once --- followed the guard.
	started, followed := false, false
	for i, raw := range lines {
		line := strings.TrimRight(string(raw), "\r\n")
		if isGuard(line) {
			if started {
				return nil, false, fmt.Errorf("line %d: %s belongs at the top of a cluster file; kubectl would apply the documents above it", i+1, guardDirective)
			}
			if err := guardVersion(line); err != nil {
				return nil, false, err
			}
			guard, started = i, true
			continue
		}
		t := strings.TrimSpace(line)
		if t == "" || strings.HasPrefix(t, "#") {
			continue
		}
		if guard >= 0 && !followed {
			if t != "---" && !strings.HasPrefix(t, "--- ") {
				break
			}
			followed = true
		}
		started = true
	}
	if guard < 0 {
		return data, false, nil
	}
	if !followed {
		return nil, false, fmt.Errorf("line %d: %s must be followed by ---", guard+1, guardDirective)
	}
	out := bytes.Clone(data)
	start := len(bytes.Join(lines[:guard], nil))
	end := start + len(bytes.TrimRight(lines[guard], "\r\n"))
	return append(out[:start], out[end:]...), true, nil
}

// startsWithGuard reports whether the first line of data that is neither blank nor a comment is a
// guard.
func startsWithGuard(data []byte) bool {
	for line := range strings.Lines(string(data)) {
		if t := strings.TrimSpace(line); t != "" && !strings.HasPrefix(t, "#") {
			return isGuard(strings.TrimRight(line, "\r\n"))
		}
	}
	return false
}

// isGuard reports whether the line is a %CHALKOS directive.
func isGuard(line string) bool {
	rest, ok := strings.CutPrefix(line, guardDirective)
	return ok && (rest == "" || rest[0] == ' ' || rest[0] == '\t')
}

// guardVersion checks the format version in the guard line.
func guardVersion(line string) error {
	fields := strings.Fields(line)
	if len(fields) != 2 {
		return fmt.Errorf("%s names the format version of the cluster files, as in %s", guardDirective, Guard)
	}
	v, err := strconv.Atoi(fields[1])
	if err != nil || v < 1 {
		return fmt.Errorf("%s %s: the format version is a positive integer, as in %s", guardDirective, fields[1], Guard)
	}
	if v > FormatVersion {
		return fmt.Errorf("%s %d is a newer format than this chalkctl reads (%d); update chalkctl", guardDirective, v, FormatVersion)
	}
	return nil
}

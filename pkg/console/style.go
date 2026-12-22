package console

import (
	"fmt"
	"io"
	"strings"

	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
)

// The console's styles only use the 16 colours of the Linux console. Flavors' tabs use the exported
// ones.
var (
	// TitleStyle marks the hostname and headings.
	TitleStyle = lipgloss.NewStyle().Bold(true)
	// ErrorStyle marks errors.
	ErrorStyle = lipgloss.NewStyle().Foreground(lipgloss.Color("1"))
	// OKStyle marks good health.
	OKStyle = lipgloss.NewStyle().Foreground(lipgloss.Color("2"))
	// WarnStyle marks warnings.
	WarnStyle = lipgloss.NewStyle().Foreground(lipgloss.Color("3"))
	// GreyStyle marks what is not available.
	GreyStyle = lipgloss.NewStyle().Foreground(lipgloss.Color("8"))

	activeTabStyle = lipgloss.NewStyle().Reverse(true)
	selectedStyle  = lipgloss.NewStyle().Reverse(true)
)

// fit cuts a line to width columns.
func fit(s string, width int) string { return ansi.Truncate(s, width, "") }

// block formats s as exactly height lines, each cut to width. Extra lines are dropped and missing
// ones are empty.
func block(s string, width, height int) string {
	lines := strings.Split(s, "\n")
	if len(lines) > height {
		lines = lines[:height]
	}
	for i := range lines {
		lines[i] = fit(lines[i], width)
	}
	for len(lines) < height {
		lines = append(lines, "")
	}
	return strings.Join(lines, "\n")
}

// wrapWords formats label and text on rows of the given width, broken at spaces. Later rows are
// indented to the start of the text.
func wrapWords(label, text string, width int) []string {
	indent := strings.Repeat(" ", len(label)+1)
	row := label
	var rows []string
	for i, w := range strings.Fields(text) {
		if i > 0 && ansi.StringWidth(row)+1+ansi.StringWidth(w) > width {
			rows = append(rows, row)
			row = indent + w
			continue
		}
		row += " " + w
	}
	return append(rows, row)
}

// Clean makes text safe to print on the screen. A tab becomes spaces up to the next multiple of 8
// columns. Every other control character is shown as \xNN, including the escape that starts a
// terminal's control sequences. Newlines stay.
func Clean(s string) string {
	if !strings.ContainsFunc(s, func(r rune) bool { return r != '\n' && isControl(r) }) {
		return s
	}
	var b strings.Builder
	col := 0
	for _, r := range s {
		switch {
		case r == '\n':
			b.WriteRune(r)
			col = 0
		case r == '\t':
			n := 8 - col%8
			b.WriteString(strings.Repeat(" ", n))
			col += n
		case isControl(r):
			fmt.Fprintf(&b, "\\x%02x", r)
			col += 4
		default:
			b.WriteRune(r)
			col += ansi.StringWidth(string(r))
		}
	}
	return b.String()
}

// isControl reports whether r is a C0 or C1 control character or DEL.
func isControl(r rune) bool { return r < 0x20 || r == 0x7f || (r >= 0x80 && r < 0xa0) }

// lineBreaks replaces line breaks with spaces, for OneLine.
var lineBreaks = strings.NewReplacer("\r\n", " ", "\n", " ", "\r", " ")

// OneLine cleans s for a single line of the screen and replaces its line breaks with spaces.
func OneLine(s string) string { return Clean(lineBreaks.Replace(s)) }

// wrapChars formats label and text on rows of the given width. The text may be broken anywhere.
// Later rows are indented to the start of the text.
func wrapChars(label, text string, width int) []string {
	indent := strings.Repeat(" ", len(label)+1)
	room := max(1, width-len(indent))
	row := label + " "
	var rows []string
	for len(text) > room {
		rows = append(rows, row+text[:room])
		row, text = indent, text[room:]
	}
	return append(rows, row+text)
}

// Wrap breaks lines of text that are wider than width at spaces. The continuation rows are indented
// by two more spaces than the line. A word wider than width is not broken. text must not contain
// styles, because a style could span a break. Apply styles to each row afterwards.
func Wrap(text string, width int) string {
	var rows []string
	for _, line := range strings.Split(text, "\n") {
		if ansi.StringWidth(line) <= width {
			rows = append(rows, line)
			continue
		}
		lead := line[:len(line)-len(strings.TrimLeft(line, " "))]
		indent := lead + "  "
		row := lead
		for i, w := range strings.Fields(line) {
			switch {
			case i == 0:
				row += w
			case ansi.StringWidth(row)+1+ansi.StringWidth(w) > width:
				rows = append(rows, row)
				row = indent + w
			default:
				row += " " + w
			}
		}
		rows = append(rows, row)
	}
	return strings.Join(rows, "\n")
}

// Section returns the text that write produces, or its error, cleaned for the screen.
func Section(write func(io.Writer) error) string {
	var b strings.Builder
	if err := write(&b); err != nil {
		fmt.Fprintln(&b, err)
	}
	return Clean(b.String())
}

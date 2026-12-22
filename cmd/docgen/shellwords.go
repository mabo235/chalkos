package main

import (
	"regexp"
	"slices"
	"strings"
)

// commands returns the simple commands of a line. These include the commands in command
// substitutions, $(…) or backticks, also within double quotes.
func commands(line string) [][]string {
	cmds := simpleCommands(words(line))
	for _, inner := range quotedSubstitutions(line) {
		cmds = append(cmds, commands(inner)...)
	}
	return cmds
}

// operators end a simple command; redirections end its arguments. A placeholder such as <node>
// counts as an argument, although a shell would read it as a redirection.
var (
	operators    = []string{"|", "||", "&&", ";", "&", "(", ")"}
	redirections = regexp.MustCompile(`^[0-9]*(>|>>|<|<<|>&|<&|&>)`)
	placeholder  = regexp.MustCompile(`^<[A-Za-z0-9._-]+>$`)
)

// substitution replaces a command substitution in the command around it. The substitution's own
// command is listed separately.
const substitution = "$(…)"

// simpleCommands splits words at shell operators and command substitutions. It drops redirections
// and a comment at the end.
func simpleCommands(ws []string) [][]string {
	var cmds [][]string
	var cur []string
	// outer are the commands interrupted by a substitution that is still open, and opened how each
	// substitution was opened.
	var outer [][]string
	var opened []string
	target := false
	for _, w := range ws {
		closes := len(opened) > 0 && (w == ")" && opened[len(opened)-1] == "$(" || w == "`" && opened[len(opened)-1] == "`")
		switch {
		case w == "#":
			return append(cmds, cur)
		case closes:
			cmds = append(cmds, cur)
			cur = append(outer[len(outer)-1], substitution)
			outer, opened = outer[:len(outer)-1], opened[:len(opened)-1]
		case w == "$(" || w == "`":
			outer, opened = append(outer, cur), append(opened, w)
			cur = nil
		case slices.Contains(operators, w):
			cmds, cur = append(cmds, cur), nil
		case redirections.MatchString(w) && !placeholder.MatchString(w):
			// If the redirection's target is a separate word, it is not an argument either.
			target = redirections.ReplaceAllString(w, "") == ""
		case target:
			target = false
		default:
			cur = append(cur, w)
		}
	}
	cmds = append(cmds, cur)
	return append(cmds, outer...)
}

// words splits a command line roughly like a shell: quotes group, a backslash escapes, and
// operators are separate words. Expansions are not expanded. A command substitution within double
// quotes stays part of its word.
func words(line string) []string {
	var ws []string
	var cur strings.Builder
	inWord := false
	flush := func() {
		if inWord {
			ws = append(ws, cur.String())
			cur.Reset()
			inWord = false
		}
	}
	for i := 0; i < len(line); i++ {
		c := line[i]
		switch {
		case c == ' ' || c == '\t':
			flush()
		case c == '#' && !inWord:
			flush()
			return append(ws, "#")
		case c == '\'':
			inWord = true
			end := strings.IndexByte(line[i+1:], c)
			if end < 0 {
				cur.WriteString(line[i+1:])
				i = len(line)
				continue
			}
			cur.WriteString(line[i+1 : i+1+end])
			i += end + 1
		case c == '"':
			inWord = true
			end := closingQuote(line, i)
			for j := i + 1; j < end; j++ {
				if line[j] == '\\' && j+1 < end {
					j++
				}
				cur.WriteByte(line[j])
			}
			i = end
		case c == '\\' && i+1 < len(line):
			inWord = true
			i++
			cur.WriteByte(line[i])
		case c == '$' && i+1 < len(line) && line[i+1] == '(':
			flush()
			ws = append(ws, "$(")
			i++
		case c == '&' && (inWord && strings.HasSuffix(cur.String(), ">") || inWord && strings.HasSuffix(cur.String(), "<") || i+1 < len(line) && line[i+1] == '>'):
			// Part of a redirection: 2>&1, <&3, &>file.
			inWord = true
			cur.WriteByte(c)
		case c == '|' || c == '&' || c == ';' || c == '(' || c == ')' || c == '`':
			flush()
			op := string(c)
			if i+1 < len(line) && (c == '|' || c == '&') && line[i+1] == c {
				op += string(c)
				i++
			}
			ws = append(ws, op)
		default:
			inWord = true
			cur.WriteByte(c)
		}
	}
	flush()
	return ws
}

// closingQuote returns the index of the double quote that closes the one at open, or len(s) if
// there is none. It skips escaped characters and command substitutions.
func closingQuote(s string, open int) int {
	for j := open + 1; j < len(s); j++ {
		switch {
		case s[j] == '\\':
			j++
		case s[j] == '$' && j+1 < len(s) && s[j+1] == '(':
			j = closingParen(s, j+1)
		case s[j] == '"':
			return j
		}
	}
	return len(s)
}

// closingParen returns the index of the parenthesis that closes the one at open, or len(s) if there
// is none. It skips quoted text.
func closingParen(s string, open int) int {
	depth := 0
	for j := open; j < len(s); j++ {
		switch s[j] {
		case '\\':
			j++
		case '\'':
			k := strings.IndexByte(s[j+1:], '\'')
			if k < 0 {
				return len(s)
			}
			j += k + 1
		case '"':
			j = closingQuote(s, j)
		case '(':
			depth++
		case ')':
			if depth--; depth == 0 {
				return j
			}
		}
	}
	return len(s)
}

// quotedSubstitutions returns the commands of the command substitutions, $(…) or backticks,
// within double quotes of a line. They are collected separately because words keeps them inside
// their words. A comment is ignored.
func quotedSubstitutions(line string) []string {
	var subs []string
	for i := 0; i < len(line); i++ {
		switch line[i] {
		case '\\':
			i++
		case '#':
			if i == 0 || line[i-1] == ' ' || line[i-1] == '\t' {
				return subs
			}
		case '\'':
			k := strings.IndexByte(line[i+1:], '\'')
			if k < 0 {
				return subs
			}
			i += k + 1
		case '"':
			end := closingQuote(line, i)
			for j := i + 1; j < end; j++ {
				switch {
				case line[j] == '\\':
					j++
				case line[j] == '$' && j+1 < end && line[j+1] == '(':
					closing := closingParen(line, j+1)
					subs = append(subs, line[j+2:min(closing, len(line))])
					j = closing
				case line[j] == '`':
					closing := end
					if k := strings.IndexByte(line[j+1:end], '`'); k >= 0 {
						closing = j + 1 + k
					}
					subs = append(subs, line[j+1:closing])
					j = closing
				}
			}
			i = end
		}
	}
	return subs
}

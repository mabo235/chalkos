// Package strs formats lists and counts for messages and flags, such as "a, b and c" and "2 nodes",
// and escapes unit names.
package strs

import (
	"fmt"
	"strings"
)

// Join joins the results of String for each of xs, separated by sep.
func Join[T fmt.Stringer](xs []T, sep string) string {
	list := make([]string, len(xs))
	for i, x := range xs {
		list[i] = x.String()
	}
	return strings.Join(list, sep)
}

// And returns the names as a list such as "a, b and c". Without names it is empty.
func And(names []string) string { return list(names, "and") }

// Or returns the names as a list such as "a, b or c". Without names it is empty.
func Or(names []string) string { return list(names, "or") }

// list returns the names separated by commas, with conj between the last two.
func list(names []string, conj string) string {
	if len(names) < 2 {
		return strings.Join(names, "")
	}
	return strings.Join(names[:len(names)-1], ", ") + " " + conj + " " + names[len(names)-1]
}

// Count returns n and the noun, which is plural unless n is one: "1 node", "2 nodes".
func Count[N ~int | ~uint32 | ~uint64](n N, noun string) string {
	if n == 1 {
		return "1 " + noun
	}
	return fmt.Sprintf("%d %ss", n, noun)
}

// UnitEscape escapes s for a unit name as systemd-escape does. ASCII letters, digits, ':', '_' and
// every '.' after the first byte are unchanged. '/' becomes '-', and every other byte becomes \xNN.
func UnitEscape(s string) string {
	var b strings.Builder
	for i := range len(s) {
		c := s[i]
		switch {
		case c == '/':
			b.WriteByte('-')
		case c == '.' && i > 0, c == ':', c == '_',
			'0' <= c && c <= '9', 'a' <= c && c <= 'z', 'A' <= c && c <= 'Z':
			b.WriteByte(c)
		default:
			fmt.Fprintf(&b, `\x%02x`, c)
		}
	}
	return b.String()
}

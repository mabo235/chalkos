// Package dns checks the syntax of DNS names and of the record data in Unbound's local-data, for
// the rules' isDNSName() and isRecordData(). It only imports the standard library, so that a
// renderer built without chalkos's other packages can use it too.
package dns

import (
	"net/netip"
	"regexp"
	"strconv"
	"strings"
)

// name matches a lower-case DNS name without the root's dot. Labels may contain underscores,
// because the names of SRV records do.
var name = regexp.MustCompile(`^([a-z0-9_]([-a-z0-9_]{0,61}[a-z0-9])?\.)*[a-z0-9_]([-a-z0-9_]{0,61}[a-z0-9])?$`)

// IsName reports whether s is a lower-case DNS name of at most 253 characters, without the root's
// dot. Such a name has no quote, space, hash or line break, which would be syntax in Unbound's
// config.
func IsName(s string) bool {
	return len(s) <= 253 && name.MatchString(s)
}

// IsRecordData reports whether v is valid data for a record of type t in Unbound's local-data.
func IsRecordData(t, v string) bool {
	switch t {
	case "A", "AAAA":
		a, err := netip.ParseAddr(v)
		return err == nil && a.Zone() == "" && a.Is4() == (t == "A") && !a.Is4In6()
	case "CNAME", "PTR":
		return IsName(v)
	case "MX", "SRV":
		n := map[string]int{"MX": 1, "SRV": 3}[t]
		f := strings.Split(v, " ")
		if len(f) != n+1 {
			return false
		}
		for _, x := range f[:n] {
			if u, err := strconv.ParseUint(x, 10, 16); err != nil || strconv.FormatUint(u, 10) != x {
				return false
			}
		}
		return IsName(f[n])
	case "TXT":
		return v != "" && len(v) <= 255 && !strings.ContainsAny(v, "\"'\\") &&
			strings.IndexFunc(v, func(r rune) bool { return r < ' ' || r > '~' }) < 0
	}
	return false
}

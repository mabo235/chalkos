package diagnostics

import (
	"errors"
	"fmt"
	"maps"
	"net/netip"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

var (
	// hostnameLabel matches a label of a DNS name: letters, digits, underscores and hyphens. It
	// cannot start with a hyphen, so no name can be read as an option, nor end with one.
	hostnameLabel = regexp.MustCompile(`^[A-Za-z0-9_]([A-Za-z0-9_-]{0,61}[A-Za-z0-9_])?$`)
	// interfaceName matches the name of a network interface, up to 15 characters as in Linux. It
	// excludes characters that a command could read as an option or a path.
	interfaceName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,14}$`)
)

// Required reports whether a call must give the parameter.
func (p Parameter) Required() bool { return !p.Optional && p.Default == "" }

// check returns an error if the declaration does not fit the parameter's type.
func (p Parameter) check() error {
	if !slices.Contains(parameterTypes, p.Type) {
		return fmt.Errorf("its type is %q, not one of %s", p.Type, strings.Join(parameterTypes, ", "))
	}
	if (p.Min != nil || p.Max != nil) && p.Type != TypeInt {
		return errors.New("only an int parameter has min and max")
	}
	if p.Min != nil && p.Max != nil && *p.Min > *p.Max {
		return fmt.Errorf("its min %d is above its max %d", *p.Min, *p.Max)
	}
	if (len(p.Values) > 0) != (p.Type == TypeEnum) {
		return errors.New("an enum parameter has values, and no other does")
	}
	for _, v := range p.Values {
		if err := argument(v); err != nil {
			return fmt.Errorf("its value %w", err)
		}
	}
	if (p.Regex != "") != (p.Type == TypePattern) {
		return errors.New("a pattern parameter has a regex, and no other does")
	}
	if p.Type == TypePattern {
		if !strings.HasPrefix(p.Regex, "^") || !strings.HasSuffix(p.Regex, "$") {
			return fmt.Errorf("its regex %q is not anchored with ^ and $", p.Regex)
		}
		if _, err := p.whole(); err != nil {
			return fmt.Errorf("its regex: %w", err)
		}
	}
	if p.Default != "" {
		if p.Optional {
			return errors.New("it is optional and has a default; a default fills the arguments that name it, optional drops them")
		}
		if _, err := p.value(p.Default); err != nil {
			return fmt.Errorf("its default: %w", err)
		}
	}
	return nil
}

// value checks s against the parameter's type and returns the form that is passed to the command.
// This form can never be read as an option and has no control characters.
func (p Parameter) value(s string) (string, error) {
	v, err := p.typed(s)
	if err != nil {
		return "", err
	}
	if err := argument(v); err != nil {
		return "", err
	}
	return v, nil
}

// typed checks s against the parameter's type and returns its canonical form.
func (p Parameter) typed(s string) (string, error) {
	switch p.Type {
	case TypeAddress:
		a, err := netip.ParseAddr(s)
		if err != nil {
			return "", fmt.Errorf("%q is no IPv4 or IPv6 address", s)
		}
		if a.Zone() != "" && !interfaceName.MatchString(a.Zone()) {
			return "", fmt.Errorf("%q has a zone that is no interface name", s)
		}
		return a.String(), nil
	case TypePrefix:
		prefix, err := netip.ParsePrefix(s)
		if err != nil {
			return "", fmt.Errorf("%q is no IPv4 or IPv6 prefix, such as 192.0.2.0/24", s)
		}
		return prefix.String(), nil
	case TypeHostname:
		name := strings.TrimSuffix(s, ".")
		if name == "" || len(name) > 253 {
			return "", fmt.Errorf("%q is no DNS name", s)
		}
		for _, label := range strings.Split(name, ".") {
			if !hostnameLabel.MatchString(label) {
				return "", fmt.Errorf("%q is no DNS name", s)
			}
		}
		// Make the name fully qualified, so that no search list applies. The dot also shows that a
		// single label is a name. drill, for example, could read it as a record type or class
		// otherwise.
		return name + ".", nil
	case TypeInterface:
		if !interfaceName.MatchString(s) {
			return "", fmt.Errorf("%q is no interface name", s)
		}
		return s, nil
	case TypeInt:
		n, err := strconv.ParseInt(s, 10, 64)
		if err != nil {
			return "", fmt.Errorf("%q is no integer", s)
		}
		if p.Min != nil && n < *p.Min || p.Max != nil && n > *p.Max {
			return "", fmt.Errorf("%d is not %s", n, p.bounds())
		}
		return strconv.FormatInt(n, 10), nil
	case TypeEnum:
		if !slices.Contains(p.Values, s) {
			return "", fmt.Errorf("%q is not one of %s", s, strings.Join(p.Values, ", "))
		}
		return s, nil
	case TypePattern:
		re, err := p.whole()
		if err != nil {
			return "", fmt.Errorf("its regex: %w", err)
		}
		if !re.MatchString(s) {
			return "", fmt.Errorf("%q does not match %s", s, p.Regex)
		}
		return s, nil
	}
	return "", fmt.Errorf("the type %q is unknown", p.Type)
}

// whole returns a pattern parameter's regex, changed to match the whole value even if it has
// alternatives.
func (p Parameter) whole() (*regexp.Regexp, error) {
	return regexp.Compile("^(?:" + p.Regex + ")$")
}

// argument refuses a value that a program could read as an option. It also refuses control
// characters, which could break a line of output or end the argument early. This applies whatever
// the parameter's declaration allows.
func argument(s string) error {
	if strings.HasPrefix(s, "-") {
		return fmt.Errorf("%q starts with \"-\"", s)
	}
	if strings.ContainsFunc(s, func(r rune) bool { return r < 0x20 || r == 0x7f }) {
		return fmt.Errorf("%q holds a control character", s)
	}
	return nil
}

// bounds describes the allowed integers of an int parameter that has a bound.
func (p Parameter) bounds() string {
	switch {
	case p.Min != nil && p.Max != nil:
		return fmt.Sprintf("from %d to %d", *p.Min, *p.Max)
	case p.Min != nil:
		return fmt.Sprintf("at least %d", *p.Min)
	default:
		return fmt.Sprintf("at most %d", *p.Max)
	}
}

// values checks a call's arguments and returns them by parameter in the canonical form of their
// type. Missing ones get their defaults. A missing optional parameter is left out.
func (d Definition) values(args map[string]string) (map[string]string, error) {
	for _, name := range slices.Sorted(maps.Keys(args)) {
		if _, ok := d.Parameters[name]; !ok {
			return nil, fmt.Errorf("it has no parameter %s; %s", name, d.takes())
		}
	}
	values := map[string]string{}
	for _, name := range d.ParameterNames() {
		p := d.Parameters[name]
		v, given := args[name]
		switch {
		case !given && p.Default != "":
			v = p.Default
		case !given && p.Optional:
			continue
		case !given:
			return nil, fmt.Errorf("it needs %s=<%s>", name, p.Type)
		}
		v, err := p.value(v)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
		values[name] = v
	}
	return values, nil
}

// Call checks a call's arguments, by parameter name, and returns the command line and the network
// namespace to run it in. The namespace is empty for the host's.
//
// Each placeholder is replaced by its argument in canonical form, or by the parameter's default. If
// the call leaves out an optional parameter, the command's arguments that contain it are dropped.
// The namespace must be a plain file name below NamespaceDir, so that a call cannot escape with a
// slash or dots.
func (d Definition) Call(args map[string]string) (argv []string, ns string, err error) {
	values, err := d.values(args)
	if err != nil {
		return nil, "", err
	}
	argv = []string{d.Command[0]}
	for _, arg := range d.Command[1:] {
		dropped := false
		filled := placeholder.ReplaceAllStringFunc(arg, func(m string) string {
			v, ok := values[m[1:len(m)-1]]
			dropped = dropped || !ok
			return v
		})
		if !dropped {
			argv = append(argv, filled)
		}
	}
	if d.NetworkNamespace == "" {
		return argv, "", nil
	}
	ns = placeholder.ReplaceAllStringFunc(d.NetworkNamespace, func(m string) string { return values[m[1:len(m)-1]] })
	if err := checkNamespace(ns); err != nil {
		return nil, "", err
	}
	return argv, ns, nil
}

// checkNamespace returns an error if ns is not a plain file name below NamespaceDir.
func checkNamespace(ns string) error {
	if !filledNamespace.MatchString(ns) {
		return fmt.Errorf("the network namespace %q is no name below %s", ns, NamespaceDir)
	}
	return nil
}

// ParameterNames returns the required parameters and then the others. Both groups are in the order
// in which the command first uses them.
func (d Definition) ParameterNames() []string {
	var required, others []string
	for _, name := range d.named() {
		p, ok := d.Parameters[name]
		switch {
		case !ok:
		case p.Required():
			required = append(required, name)
		default:
			others = append(others, name)
		}
	}
	return append(required, others...)
}

// takes lists the parameters that a call may give.
func (d Definition) takes() string {
	names := d.ParameterNames()
	if len(names) == 0 {
		return "it takes none"
	}
	return "it takes " + strings.Join(names, ", ")
}

package schema

import (
	"errors"
	"fmt"
	"net/netip"
	"strconv"
	"strings"

	"github.com/santhosh-tekuri/jsonschema/v6"

	"github.com/chalkos-dev/chalkos/pkg/imageref"
)

// formats are the "format" values that the kinds' schemas use in addition to those of JSON Schema.
// Each accepts only values that the rules' CEL functions and the renderers can parse, so a valid
// value works everywhere. For example, ip refuses zones. Image references are what imageref.Parse
// reads.
var formats = []*jsonschema.Format{
	{Name: "ip", Validate: validateIP},
	{Name: "cidr", Validate: validateCIDR},
	{Name: "port-range", Validate: validatePortRange},
	{Name: "image-reference", Validate: validateImageReference},
	{Name: "versioned-image-reference", Validate: validateVersionedImageReference},
}

// The errors of the formats. They follow "'<value>' is not valid <format>: ".
var (
	errNotIP        = errors.New("an address is an IPv4 address of four numbers from 0 to 255 without leading zeros, or an IPv6 address without a zone")
	errNotCIDR      = errors.New("an address range is an address, a slash and a prefix length of at most 32 for IPv4 or 128 for IPv6")
	errNotPortRange = errors.New(`a range of ports is "<first>-<last>", each from 1 to 65535, and the first no higher than the last`)
	errQuotedPort   = errors.New(errNotPortRange.Error() + "; a single port is a number, unquoted")
	errNotImage     = errors.New("an image reference names its registry, its repository and a tag, a digest or both, as registry.example/app:v1.2.3@sha256:<digest>")
	errNotVersioned = errors.New("this image names its version in its tag, as registry.example/app:v1.2.3, optionally followed by @sha256:<digest>; a reference by digest alone or with another tag has no version")
)

// validateImageReference accepts references that imageref.Parse can read.
func validateImageReference(v any) error {
	s, ok := v.(string)
	if !ok {
		return nil
	}
	if _, err := imageref.Parse(s); err != nil {
		return notImage(err)
	}
	return nil
}

// notImage returns the error for a value that imageref.Parse refused. It has the problem Parse
// found and explains what a reference looks like.
func notImage(err error) error {
	if cause := errors.Unwrap(err); cause != nil {
		err = cause
	}
	return fmt.Errorf("%w; %w", err, errNotImage)
}

// validateVersionedImageReference accepts references that imageref.Parse can read and whose tag is
// a version.
func validateVersionedImageReference(v any) error {
	s, ok := v.(string)
	if !ok {
		return nil
	}
	r, err := imageref.Parse(s)
	if err != nil {
		return notImage(err)
	}
	if _, err := r.Version(); err != nil {
		return errNotVersioned
	}
	return nil
}

// validateIP accepts addresses that netip.ParseAddr can read and that have no zone. It ignores
// values that are not strings, because "type" checks those.
func validateIP(v any) error {
	s, ok := v.(string)
	if !ok {
		return nil
	}
	if a, err := netip.ParseAddr(s); err != nil || a.Zone() != "" {
		return errNotIP
	}
	return nil
}

// validateCIDR accepts address ranges that netip.ParsePrefix can read.
func validateCIDR(v any) error {
	s, ok := v.(string)
	if !ok {
		return nil
	}
	if _, err := netip.ParsePrefix(s); err != nil {
		return errNotCIDR
	}
	return nil
}

// validatePortRange accepts a port range "<first>-<last>" that PortRange can read.
func validatePortRange(v any) error {
	s, ok := v.(string)
	if !ok {
		return nil
	}
	if _, _, ok := PortRange(s); !ok {
		return errNotPortRange
	}
	if !strings.Contains(s, "-") {
		return errQuotedPort
	}
	return nil
}

// PortRange returns the first and last port of s, which is a port or a range "<first>-<last>". A
// single port is a range of one. Ports are decimal numbers from 1 to 65535 without a sign or
// leading zeros. The first must not be higher than the last.
func PortRange(s string) (first, last int, ok bool) {
	a, b, isRange := strings.Cut(s, "-")
	if !isRange {
		b = a
	}
	first, okA := port(a)
	last, okB := port(b)
	if !okA || !okB || first > last {
		return 0, 0, false
	}
	return first, last, true
}

// port parses s as a port: a number from 1 to 65535 in the format of strconv.Itoa.
func port(s string) (int, bool) {
	n, err := strconv.Atoi(s)
	if err != nil || n < 1 || n > 65535 || strconv.Itoa(n) != s {
		return 0, false
	}
	return n, true
}

// FormatNames returns the "format" values that the kinds' schemas use in addition to those of JSON
// Schema.
func FormatNames() []string {
	names := make([]string, len(formats))
	for i, f := range formats {
		names[i] = f.Name
	}
	return names
}
